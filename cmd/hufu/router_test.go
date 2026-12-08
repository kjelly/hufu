package main

import (
	"context"
	"testing"

	"github.com/kjelly/hufu/internal/sidecar"
)

func TestRoute_UnresolvedNaturalLanguageFailsSafeToTeam(t *testing.T) {
	router := NewExecutionRouter(nil, nil)
	dec := mustRoute(t, router, t.Context(), "fix typo in main.go", "")
	if dec.Route != RouteTeam {
		t.Fatalf("route = %s, want safe team fallback", dec.Route)
	}
	if dec.Team != "" || dec.Confidence != 0 || len(dec.Reasons) == 0 {
		t.Fatalf("unexpected fallback decision: %#v", dec)
	}
}

func TestRoute_ExplicitFlagOverrides(t *testing.T) {
	router := NewExecutionRouter(nil, nil)
	ctx := context.Background()

	origRoute := opts.routeMode
	defer func() { opts.routeMode = origRoute }()

	opts.routeMode = "fast"
	decFast := mustRoute(t, router, ctx, "research and implement a complex multi-agent framework across packages", "")
	if decFast.Route != RouteFast {
		t.Errorf("expected RouteFast with --route fast override, got %s", decFast.Route)
	}

	opts.routeMode = "team"
	decTeam := mustRoute(t, router, ctx, "what is hufu?", "")
	if decTeam.Route != RouteTeam {
		t.Errorf("expected RouteTeam with --route team override, got %s", decTeam.Route)
	}
}

func TestRoute_DefaultTeamStillRequiresStructuredResolution(t *testing.T) {
	router := NewExecutionRouter(nil, nil)
	ctx := context.Background()

	origDefault := opts.defaultTeam
	defer func() { opts.defaultTeam = origDefault }()

	opts.defaultTeam = true
	dec := mustRoute(t, router, ctx, "fix typo in doc", "default")
	if dec.Route != RouteTeam {
		t.Errorf("expected safe RouteTeam when resolver is unavailable, got %s", dec.Route)
	}
	if dec.Team != "default" {
		t.Errorf("expected team 'default', got %q", dec.Team)
	}
}

func TestRoute_ExplicitNonDefaultTeamUsesCoordinator(t *testing.T) {
	router := NewExecutionRouter(nil, nil)
	ctx := context.Background()

	origRoute := opts.routeMode
	defer func() { opts.routeMode = origRoute }()
	opts.routeMode = "auto"

	dec := mustRoute(t, router, ctx, "review recent commits", "hufu-code-review")
	if dec.Route != RouteTeam {
		t.Fatalf("explicit non-default team route = %s, want %s (reasons: %v)", dec.Route, RouteTeam, dec.Reasons)
	}
	if dec.Team != "hufu-code-review" {
		t.Fatalf("explicit non-default team = %q, want hufu-code-review", dec.Team)
	}
}

func TestRoute_SelectionPreflightContextAndCloseEncloseClassifier(t *testing.T) {
	type contextKey string
	const key contextKey = "preflight"
	wantContext := context.WithValue(context.Background(), key, "builder-context")
	var calls []string

	router := NewExecutionRouter(nil, nil)
	router.sidecarBuilder = func(context.Context) (*preflightSidecarHandle, error) {
		return &preflightSidecarHandle{
			sidecar: &sidecar.Sidecar{},
			ctx:     wantContext,
			close:   func() { calls = append(calls, "close") },
		}, nil
	}
	originalClassifier := classifyRouteWithSelectionSidecar
	classifyRouteWithSelectionSidecar = func(ctx context.Context, _ *sidecar.Sidecar, _ string) (sidecar.RouteClassification, error) {
		if ctx.Value(key) != "builder-context" {
			t.Fatalf("classifier context value = %v, want builder context", ctx.Value(key))
		}
		calls = append(calls, "classify")
		return sidecar.RouteClassification{Route: "fast", Confidence: 0.91, Reason: "test"}, nil
	}
	t.Cleanup(func() { classifyRouteWithSelectionSidecar = originalClassifier })

	decision := mustRoute(t, router, context.Background(), "consider the implications of this request carefully before choosing the appropriate execution path for the work", "")
	if decision.Route != RouteFast {
		t.Fatalf("route = %s, want %s", decision.Route, RouteFast)
	}
	if decision.Confidence != 0.91 {
		t.Fatalf("confidence = %v, want 0.91", decision.Confidence)
	}
	if got, want := len(calls), 2; got != want || calls[0] != "classify" || calls[1] != "close" {
		t.Fatalf("classifier/close order = %v, want [classify close]", calls)
	}
}

func TestRoute_LowConfidenceFastClassificationFailsSafeToTeam(t *testing.T) {
	router := NewExecutionRouter(nil, &sidecar.Sidecar{})
	originalClassifier := classifyRouteWithSelectionSidecar
	classifyRouteWithSelectionSidecar = func(context.Context, *sidecar.Sidecar, string) (sidecar.RouteClassification, error) {
		return sidecar.RouteClassification{Route: "fast", Confidence: 0.59, Reason: "uncertain"}, nil
	}
	t.Cleanup(func() { classifyRouteWithSelectionSidecar = originalClassifier })

	decision := mustRoute(t, router, t.Context(), "ambiguous task", "")
	if decision.Route != RouteTeam || decision.Team != "" || decision.Confidence != 0 {
		t.Fatalf("low-confidence decision = %#v, want safe team fallback", decision)
	}
}

func TestRoute_CanEscalateToTeam(t *testing.T) {
	router := NewExecutionRouter(nil, nil)
	fastDec := RouteDecision{Route: RouteFast, Team: "default"}
	teamDec := RouteDecision{Route: RouteTeam, Team: "dev-team"}

	// Fast route escalation scenarios
	esc, reason := router.CanEscalateToTeam(fastDec, 2, 0, true)
	if !esc || reason == "" {
		t.Errorf("expected escalation when multi-agent is required")
	}

	esc, reason = router.CanEscalateToTeam(fastDec, 3, 2, false)
	if !esc || reason == "" {
		t.Errorf("expected escalation on repeated errors")
	}

	esc, reason = router.CanEscalateToTeam(fastDec, 10, 0, false)
	if !esc || reason == "" {
		t.Errorf("expected escalation when step budget exceeded")
	}

	esc, _ = router.CanEscalateToTeam(fastDec, 2, 0, false)
	if esc {
		t.Errorf("expected no escalation for simple fast execution")
	}

	// Team route never escalates
	esc, _ = router.CanEscalateToTeam(teamDec, 10, 5, true)
	if esc {
		t.Errorf("already on RouteTeam, should not escalate")
	}
}

func mustRoute(t *testing.T, router *ExecutionRouter, ctx context.Context, prompt, targetTeam string) RouteDecision {
	t.Helper()
	decision, err := router.Route(ctx, prompt, targetTeam)
	if err != nil {
		t.Fatalf("Route(%q, %q): %v", prompt, targetTeam, err)
	}
	return decision
}
