package team

import (
	"context"
	"errors"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
)

type budgetStreamModel struct {
	costAdmissionLanguageModel
	run func(context.Context, func(fantasy.StreamPart) bool)
}

func (m *budgetStreamModel) Stream(ctx context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls++
	return func(yield func(fantasy.StreamPart) bool) { m.run(ctx, yield) }, nil
}

func TestProviderTokenSettlement(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage *agent.ProviderInvocationUsage
		want  int64
		fail  bool
	}{
		{"normal", &agent.ProviderInvocationUsage{InputTokens: 5, OutputTokens: 3, TotalTokens: 8}, 8, false},
		{"cancelled", &agent.ProviderInvocationUsage{TotalTokens: 12, OutputTokens: 2}, 12, true},
		{"failed with usage", &agent.ProviderInvocationUsage{TotalTokens: 17, OutputTokens: 3}, 17, true},
		{"cached total", &agent.ProviderInvocationUsage{InputTokens: 7, CacheReadTokens: 5, CacheCreationTokens: 2, OutputTokens: 3, TotalTokens: 17}, 17, false},
		{"components", &agent.ProviderInvocationUsage{InputTokens: 7, CacheReadTokens: 5, CacheCreationTokens: 2, OutputTokens: 3}, 17, false},
		{"reported zero", &agent.ProviderInvocationUsage{}, 0, false},
		{"unknown", nil, -1, true},
		{"inconsistent cache total", &agent.ProviderInvocationUsage{InputTokens: 7, OutputTokens: 3, CacheReadTokens: 5, TotalTokens: 10}, -1, false},
		{"overrun", &agent.ProviderInvocationUsage{TotalTokens: 10001, OutputTokens: 3}, 10001, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t)
			c.initEventStore()
			c.SetBudget(0, 10000)
			attempt := newAttemptBudget(10000)
			ctx := context.WithValue(t.Context(), attemptBudgetKey{}, attempt)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			var held, before int64
			inner := &budgetStreamModel{run: func(ctx context.Context, yield func(fantasy.StreamPart) bool) {
				held = c.Budget().Reserved()
				before, _ = attempt.snapshot()
				agent.ObserveProviderResponseUsage(ctx, tc.usage)
				if tc.name == "cancelled" {
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "a"})
					cancel()
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: context.Canceled})
					return
				}
				if tc.fail {
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: errors.New("interrupted")})
					return
				}
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "a"})
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "a", Delta: "ok"})
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "a"})
				finish := fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: fantasy.Usage{TotalTokens: 8, OutputTokens: 3}}
				if yield(finish) && tc.name != "normal" {
					yield(finish)
				}
			}}
			const model = "ollama/gpt"
			wrapped := agent.NewAdmittedLanguageModelWithContext(model, inner, c.providerAdmission(), providerAdmissionTestContext(t, model))
			_, _, err := c.runAgentWithStatusAndHistory(ctx, fantasy.NewAgent(wrapped, fantasy.WithMaxRetries(0)), "worker", "prompt", nil, &taskTiming{})
			if inner.calls != 1 || held <= 0 || (err != nil) != tc.fail {
				t.Fatalf("calls=%d held=%d err=%v", inner.calls, held, err)
			}
			want := tc.want
			var wantEstimate, wantOutput int64
			if want < 0 {
				want = held
				wantEstimate = held
				wantOutput = held - before
			} else {
				wantOutput = tc.usage.OutputTokens
			}
			if estimated, overrun := c.Budget().TokenAdjustments(); estimated != wantEstimate || overrun != max(0, want-held) {
				t.Errorf("estimated=%d overrun=%d, want %d and %d", estimated, overrun, wantEstimate, max(0, want-held))
			}
			if c.TokensUsed() != want || c.Budget().Reserved() != 0 {
				t.Errorf("used=%d reserved=%d want %d and 0", c.TokensUsed(), c.Budget().Reserved(), want)
			}
			if used, _ := attempt.snapshot(); used-before != wantOutput {
				t.Errorf("worker output charge=%d, want %d", used-before, wantOutput)
			}
			hold, err := c.reserveDispatch(1)
			c.releaseTokenStep(&hold)
			if (err != nil) != (want >= 9999) {
				t.Errorf("next dispatch error=%v", err)
			}
		})
	}
}

func TestProviderTokenRetryWithinStep(t *testing.T) {
	c := newTestCoordinator(t)
	c.SetBudget(0, 50)
	first, err := c.reserveTokenStep(40)
	if err != nil {
		t.Fatal(err)
	}
	step := &tokenStepAdmission{reservation: first, estimate: 40}
	if err := step.beginInvocation(t.Context(), c, "first"); err != nil {
		t.Fatal(err)
	}
	result := agent.ProviderInvocationResult{Usage: &agent.ProviderInvocationUsage{TotalTokens: 10}}
	step.settleInvocation(t.Context(), c, "first", result)
	if err := step.beginInvocation(t.Context(), c, "second"); err != nil {
		t.Fatal(err)
	}
	step.settleInvocation(t.Context(), c, "first", result)
	if c.Budget().Reserved() != 40 || c.TokensUsed() != 10 {
		t.Fatal("late settlement changed retry reservation")
	}
	step.settleInvocation(t.Context(), c, "second", agent.ProviderInvocationResult{})
	if err := step.beginInvocation(t.Context(), c, "third"); err == nil {
		t.Fatal("retry admitted past budget")
	}
	if c.Budget().Reserved() != 0 || c.TokensUsed() != 50 {
		t.Fatal("missing usage did not retain the reservation")
	}
}

func TestProviderTokenEstimateUncertainty(t *testing.T) {
	for _, r := range []agent.ProviderInvocationResult{{}, {Usage: &agent.ProviderInvocationUsage{}}, {Usage: &agent.ProviderInvocationUsage{InputTokens: 9, TotalTokens: 2}}} {
		if total, _, estimated := providerTokenCharge(r, 40); !estimated || total != 40 {
			t.Errorf("charge=%d estimated=%t", total, estimated)
		}
	}
	if total, _, estimated := providerTokenCharge(agent.ProviderInvocationResult{Usage: &agent.ProviderInvocationUsage{}, UsageReported: true}, 40); estimated || total != 0 {
		t.Errorf("reported zero charge=%d estimated=%t", total, estimated)
	}
}

func TestProviderTokenRestart(t *testing.T) {
	for _, tc := range []struct {
		name            string
		want, estimated int64
	}{
		{"reserved", 40, 40}, {"usage recorded", 10, 0}, {"charged", 10, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			open := func(resume bool) (*Coordinator, func()) {
				c := newTestCoordinator(t, withCoordinatorWorkspace(workspace))
				c.sessionResume.Store(resume)
				c.SetBudget(0, 50)
				end := c.beginExecutionRun()
				return c, func() {
					end()
					if err := c.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			c, closeOriginal := open(false)
			const model = "ollama/gpt"
			req := agent.ProviderRequest{ModelID: model, InvocationID: "request-one", AdmissionContext: providerAdmissionTestContext(t, model)}
			result := agent.ProviderInvocationResult{Outcome: agent.ProviderInvocationProviderError, Usage: &agent.ProviderInvocationUsage{TotalTokens: 10}}
			start := func(c *Coordinator, amount int64) context.Context {
				r, err := c.reserveTokenStep(amount)
				if err != nil {
					t.Fatal(err)
				}
				ctx := context.WithValue(t.Context(), tokenStepKey{}, &tokenStepAdmission{reservation: r, estimate: amount})
				if err := (providerRequestAdmission{c: c}).CommitProviderInvocation(ctx, req); err != nil {
					t.Fatal(err)
				}
				return ctx
			}
			ctx := start(c, 40)
			switch tc.name {
			case "usage recorded":
				c.recordProviderInvocationSettlement(ctx, req, result)
			case "charged":
				a := providerRequestAdmission{c: c}
				a.SettleProviderInvocation(ctx, req, result)
				a.SettleProviderInvocation(ctx, req, result)
				if c.TokensUsed() != 10 {
					t.Fatal("duplicate callback charged twice")
				}
			}
			closeOriginal()
			for range 2 {
				resumed, closeResume := open(true)
				events := mustReadEvents(t, resumed.eventStore)
				if err := resumed.restoreProviderTokens(events); err != nil {
					t.Fatal(err)
				}
				estimated, overrun := resumed.Budget().TokenAdjustments()
				if resumed.TokensUsed() != tc.want || estimated != tc.estimated || overrun != 0 || resumed.Budget().Reserved() != 0 {
					t.Fatalf("used=%d estimated=%d overrun=%d reserved=%d", resumed.TokensUsed(), estimated, overrun, resumed.Budget().Reserved())
				}
				closeResume()
			}
			retry, closeRetry := open(true)
			req.InvocationID = "request-two"
			ctx = start(retry, 10)
			(providerRequestAdmission{c: retry}).SettleProviderInvocation(ctx, req, result)
			closeRetry()
			final, closeFinal := open(true)
			if final.TokensUsed() != tc.want+10 {
				t.Fatalf("retry used=%d", final.TokensUsed())
			}
			hold, err := final.reserveDispatch(1)
			final.releaseTokenStep(&hold)
			if (err != nil) != (tc.want == 40) {
				t.Fatalf("dispatch after retry: %v", err)
			}
			calls := 0
			for _, event := range mustReadEvents(t, final.eventStore) {
				if event.Type == string(EventModelProfileResolved) {
					calls++
				}
			}
			if calls != 2 {
				t.Fatalf("got %d requests", calls)
			}
			closeFinal()
			fresh, closeFresh := open(false)
			closeFresh()
			next, closeNext := open(true)
			defer closeNext()
			if fresh.TokensUsed() != 0 || next.TokensUsed() != 0 {
				t.Fatal("fresh run inherited usage")
			}
		})
	}
}
