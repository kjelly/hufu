package team

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/decisionrt"
	"github.com/kjelly/hufu/internal/decisionrt/catalog"
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
	"github.com/kjelly/hufu/internal/sidecar"
	"github.com/kjelly/hufu/internal/utils"
)

func TestRuntimeAgentSelectionReplaysLargeCandidateDomain(t *testing.T) {
	c, generator := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A22"}`)
	candidates := make([]sidecar.TeamSummary, 22)
	for i := range candidates {
		candidates[i] = sidecar.TeamSummary{Name: fmt.Sprintf("worker-%d", i), Description: "Authorized candidate"}
	}
	for range 2 {
		selection, err := c.AgentPool().Sidecar().SelectAgent(t.Context(), "Select a worker", candidates)
		if err != nil || !selection.Accepted || selection.Agent != candidates[21].Name {
			t.Fatalf("selection=%#v error=%v", selection, err)
		}
	}
	records, err := c.DecisionPrimitiveResults(t.Context())
	if err != nil || len(records) != 2 || !records[1].Reused {
		t.Fatalf("records=%#v error=%v", records, err)
	}
	if generator.calls.Load() != 1 {
		t.Fatalf("provider calls=%d, want one", generator.calls.Load())
	}
}

func TestRuntimeDecisionSharedDefaultsAndConfigurationDrift(t *testing.T) {
	tests := []struct {
		name   string
		change func(*testing.T, *settings.Config)
	}{
		{"model", func(_ *testing.T, c *settings.Config) { c.SystemOne.Model = "changed-model" }},
		{"backend", func(_ *testing.T, c *settings.Config) { c.Backend = "sidecar" }},
		{"endpoint", func(_ *testing.T, c *settings.Config) { c.SystemOne.Endpoint = "http://127.0.0.1:1" }},
		{"timeout", func(_ *testing.T, c *settings.Config) { c.SystemOne.Timeout = time.Second }},
		{"credential", func(t *testing.T, _ *settings.Config) { t.Setenv("DECISION_RUNTIME_TEST_KEY", "fixture-key-after") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := newControlModelServer(t, 200, controlChoice("o", 0, .99))
			c, legacy := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A1"}`)
			t.Setenv("DECISION_RUNTIME_TEST_KEY", "fixture-key-before")
			defaults := settings.Config{Backend: "systemone", SystemOne: settings.SystemOne{Model: "shared-model", Endpoint: server.URL, APIKeyEnv: "DECISION_RUNTIME_TEST_KEY"}}.WithSource("global")
			c.session.GlobalDecisionRuntime = defaults
			invocation := sidecar.DecisionInvocation{Name: "runtime_route", Question: "Choose a route", Input: "accepted request", Options: []catalog.Option{{ID: "fast"}, {ID: "team"}}, MaxCalls: 100}
			result, err := c.runRuntimeChoice(t.Context(), nil, invocation)
			if err != nil || result.Status != decisionrt.StatusDecided || result.Model != "shared-model" {
				t.Fatalf("result=%#v error=%v", result, err)
			}
			if legacy.calls.Load() != 0 || server.calls.Load() != 1 {
				t.Fatal("unexpected extra inference")
			}
			entries, err := catalog.New(map[string]catalog.Entry{"route": {Version: "1", Kind: decisionrt.KindChoice, Question: invocation.Question, Options: invocation.Options, Agents: []string{"worker"}}}, catalog.WithRuntimeConfig(defaults))
			if err != nil {
				t.Fatal(err)
			}
			records, err := c.DecisionPrimitiveResults(t.Context())
			if err != nil || len(records) != 1 {
				t.Fatalf("records=%v error=%v", records, err)
			}
			transport := entries.Transports()["route"]
			if records[0].Transport.Model != transport.Model || records[0].Transport.Endpoint != transport.Endpoint || records[0].Transport.Sources["model"] != "global" {
				t.Fatalf("different effective defaults: %#v %#v", records[0].Transport, transport)
			}
			hash, err := defaults.Fingerprint("sidecar")
			if err != nil {
				t.Fatal(err)
			}
			c.executionPolicy = &executionPolicyState{snapshot: &ExecutionPolicySnapshot{DecisionRuntimeHash: hash}}
			tc.change(t, &c.session.GlobalDecisionRuntime)
			if _, err := c.runRuntimeChoice(t.Context(), nil, invocation); err == nil || !strings.Contains(err.Error(), "drift") {
				t.Fatalf("changed policy accepted: %v", err)
			}
			if server.calls.Load() != 1 {
				t.Fatal("drift reached provider")
			}
		})
	}
}

func TestRuntimeDecisionRepairAndBudgetReuseOnlySettled(t *testing.T) {
	c, generator := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A0"}`)
	s := c.AgentPool().Sidecar()
	invocation := sidecar.DecisionInvocation{Name: "runtime_route", Question: "Select a route", Input: "original request", Options: []catalog.Option{{ID: "fast"}, {ID: "team"}}, MaxCalls: 1}
	if _, err := c.runRuntimeChoice(t.Context(), s, invocation); err != nil {
		t.Fatal(err)
	}
	c.SetBudget(1, 0)
	c.sessionTime = time.Now().Add(-2 * time.Second)
	repair := withInvocationMetadata(t.Context(), InvocationMetadata{Purpose: "result_repair"})
	if _, err := c.runRuntimeChoice(repair, s, invocation); err != nil {
		t.Fatalf("settled replay must not spend inference budget: %v", err)
	}
	invocation.Input = "changed request"
	if _, err := c.runRuntimeChoice(repair, s, invocation); err == nil || !strings.Contains(err.Error(), "repair_inference_denied") {
		t.Fatalf("repair inferred: %v", err)
	}
	if _, err := c.runRuntimeChoice(t.Context(), s, invocation); err == nil || !strings.Contains(err.Error(), "budget_exceeded") {
		t.Fatalf("exhausted budget inferred: %v", err)
	}
	c.SetBudget(60, 0)
	c.sessionTime = time.Now()
	if _, err := c.runRuntimeChoice(t.Context(), s, invocation); err == nil || !strings.Contains(err.Error(), "call_limit") {
		t.Fatalf("exhausted call limit inferred: %v", err)
	}
	if generator.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want one", generator.calls.Load())
	}
}

func TestRuntimeDecisionConcurrentReplayAndChangedCandidates(t *testing.T) {
	c, generator := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A0"}`)
	s := c.AgentPool().Sidecar()
	invocation := sidecar.DecisionInvocation{Name: "runtime_route", Question: "Select a route", Input: map[string]string{"state": "accepted"}, Options: []catalog.Option{{ID: "fast"}, {ID: "team"}}, MaxCalls: 100}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := c.runRuntimeChoice(t.Context(), s, invocation); err != nil {
				t.Errorf("decision: %v", err)
			}
		})
	}
	wg.Wait()
	if generator.calls.Load() != 1 {
		t.Fatalf("parallel calls=%d", generator.calls.Load())
	}
	invocation.Options = []catalog.Option{{ID: "other"}, {ID: "team"}}
	if _, err := c.runRuntimeChoice(t.Context(), s, invocation); err != nil {
		t.Fatal(err)
	}
	if generator.calls.Load() != 2 {
		t.Fatal("same-sized candidate drift reused old result")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	invocation.Input = "cancelled request"
	if _, err := c.runRuntimeChoice(ctx, s, invocation); err == nil {
		t.Fatal("cancelled request accepted")
	}
	if generator.calls.Load() != 2 {
		t.Fatal("cancelled request reached provider")
	}
}

func TestRuntimeDecisionLegacySharedTransport(t *testing.T) {
	for _, name := range []string{"runtime_browser_page", "runtime_new_fixture_choice"} {
		t.Run(name, func(t *testing.T) {
			server := newControlModelServer(t, 200, controlChoice("o", 0, .99))
			c, legacy := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A1"}`)
			c.session.GlobalControlDecisions = control.Config{Model: "legacy-shared", Endpoint: server.URL, Timeout: time.Second}
			invocation := sidecar.DecisionInvocation{Name: name, Question: "Choose an outcome", Input: "fixture evidence", Options: []catalog.Option{{ID: "accepted"}, {ID: "blocked"}}, MaxCalls: 1}
			result, err := c.runRuntimeChoice(t.Context(), nil, invocation)
			if err != nil || result.Status != decisionrt.StatusDecided || result.Model != "legacy-shared" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if legacy.calls.Load() != 0 || server.calls.Load() != 1 {
				t.Fatal("shared transport did not own inference")
			}
			records, err := c.DecisionPrimitiveResults(t.Context())
			if err != nil || len(records) != 1 || records[0].Transport.Timeout != time.Second || !strings.Contains(records[0].Transport.Sources["model"], "control-decisions") {
				t.Fatalf("records=%+v err=%v", records, err)
			}
			if _, err = c.runRuntimeChoice(t.Context(), nil, invocation); err != nil || server.calls.Load() != 1 {
				t.Fatalf("replay inferred: %v", err)
			}
		})
	}
}

func TestRuntimeDecisionImplicitSystemOneAndJudgeFallback(t *testing.T) {
	server := newControlModelServer(t, 200, controlChoice("o", 0, .99))
	c, legacy := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A1"}`)
	c.session.GlobalDecisionRuntime = settings.Config{
		SystemOne: settings.SystemOne{Model: "implicit-clef", Endpoint: server.URL, Timeout: 3 * time.Second},
	}.WithSource("global")
	c.judgeModel = ""
	c.sidecarModel = ""
	c.agentPool = &mockAgentPool{}

	page, err := c.runRuntimeChoice(t.Context(), c.DecisionSidecar(), sidecar.DecisionInvocation{
		Name: "runtime_browser_page", Question: "Classify page", Input: "page body",
		Options: []catalog.Option{{ID: "readable"}, {ID: "blocked"}}, MaxCalls: 1,
	})
	if err != nil || page.Status != decisionrt.StatusDecided || page.Model != "implicit-clef" {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	won, err := c.judgeAgentResults(t.Context(), "goal", "task-1", []*agentResult{
		{model: "worker-a", output: "alpha"},
		{model: "worker-b", output: "beta"},
	})
	if err != nil || won != "alpha" {
		t.Fatalf("judge won=%q err=%v", won, err)
	}
	if legacy.calls.Load() != 0 || server.calls.Load() != 2 {
		t.Fatalf("calls legacy=%d server=%d, want 0 and 2", legacy.calls.Load(), server.calls.Load())
	}
}

func TestRuntimeControlPerPointOverridesAndProvenance(t *testing.T) {
	sharedServer := newControlModelServer(t, 200, controlChoice("o", 0, .99))
	pointServer := newControlModelServer(t, 200, controlChoice("o", 1, .95))

	// 1. Active control point without per-point overrides inherits backend provenance
	// from decision-runtime (here "team"), not "entry"; an unconfigured point keeps "default".
	cDefault, _ := newControlTestCoordinator(t, control.PathReviewer, control.ModeActive, sharedServer.URL, `{"token":"A1"}`)
	cDefault.session.Config.ControlDecisions = control.Config{Points: map[control.Point]control.PointConfig{control.PathReviewer: {Mode: control.ModeActive}}}
	cDefault.session.Config.DecisionRuntime = settings.Config{SystemOne: settings.SystemOne{Model: "shared-clef", Endpoint: sharedServer.URL}}.WithSource("team")
	if _, err := cDefault.reviewPathAccess(t.Context(), "cat /tmp/a", "/tmp/a"); err != nil {
		t.Fatalf("reviewPathAccess: %v", err)
	}
	records, err := cDefault.DecisionPrimitiveResults(t.Context())
	if err != nil || len(records) != 1 || records[0].Transport == nil {
		t.Fatalf("records=%+v err=%v", records, err)
	}
	if records[0].Transport.Sources["backend"] != "team" {
		t.Fatalf("active control point backend source = %q, want \"team\"", records[0].Transport.Sources["backend"])
	}
	cUnset, _ := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A1"}`)
	if _, err := cUnset.reviewPathAccess(t.Context(), "cat /tmp/a", "/tmp/a"); err != nil {
		t.Fatalf("reviewPathAccess unset: %v", err)
	}
	unsetRecords, err := cUnset.DecisionPrimitiveResults(t.Context())
	if err != nil || len(unsetRecords) != 1 || unsetRecords[0].Transport == nil || unsetRecords[0].Transport.Sources["backend"] != "default" {
		t.Fatalf("unset records=%+v err=%v", unsetRecords, err)
	}

	// 2. Shared systemone + per-point sidecar override for agent-matcher + per-point
	// systemone override for guard-reviewer (plus ModeOff threshold check).
	t.Setenv("POINT_GUARD_SECRET_KEY", "secret-guard-token-value")
	cMixed, sidecarGen := newControlTestCoordinator(t, control.PathReviewer, control.ModeOff, "", `{"token":"A1"}`)
	cMixed.session.GlobalDecisionRuntime = settings.Config{
		Backend:   "systemone",
		SystemOne: settings.SystemOne{Model: "shared-clef", Endpoint: sharedServer.URL, Timeout: 5 * time.Second},
	}.WithSource("global")
	cMixed.session.Config.ControlDecisions = control.Config{
		Mode: control.ModeActive,
		Points: map[control.Point]control.PointConfig{
			control.AgentMatcher: {Backend: control.BackendSidecar, Timeout: 4 * time.Second},
			control.GuardReviewer: {
				Backend:       control.BackendSystemOne,
				Model:         "guard-clef",
				Endpoint:      pointServer.URL,
				APIKeyEnv:     "POINT_GUARD_SECRET_KEY",
				Timeout:       9 * time.Second,
				MinConfidence: new(0.99),
			},
		},
	}.WithSource("team")
	RegisterProviderSecretsGlobally(cMixed.session, "")
	ctrlService, err := control.New(cMixed.session.EffectiveControlDecisions(), utils.RedactSecrets, control.WithRuntimeConfig(cMixed.session.GlobalDecisionRuntime), control.WithSidecarGenerator((&decisionSidecarResolver{defaultModel: "sidecar-model"}).generator))
	if err != nil {
		t.Fatal(err)
	}
	cMixed.controlDecisions = ctrlService

	picked, err := cMixed.selectAgentForGoal(t.Context(), "pick worker")
	if err != nil || picked != "coder" || sidecarGen.calls.Load() != 1 {
		t.Fatalf("selectAgentForGoal picked=%q err=%v sidecarCalls=%d", picked, err, sidecarGen.calls.Load())
	}
	approved, _, err := cMixed.reviewGuardCall(t.Context(), "bash", "ls", []string{"allow"})
	if err == nil || !strings.Contains(err.Error(), "abstained") || approved || pointServer.calls.Load() != 1 {
		t.Fatalf("reviewGuardCall approved=%v err=%v pointCalls=%d (want abstained at 0.95 < 0.99)", approved, err, pointServer.calls.Load())
	}
	mixedRecords, err := cMixed.DecisionPrimitiveResults(t.Context())
	if err != nil || len(mixedRecords) != 2 {
		t.Fatalf("mixedRecords=%+v err=%v", mixedRecords, err)
	}
	if mixedRecords[0].Transport.Backend != "sidecar" || mixedRecords[0].Transport.Timeout != 4*time.Second || !strings.Contains(mixedRecords[0].Transport.Sources["backend"], "points.agent-matcher.backend") {
		t.Fatalf("agent-matcher transport = %+v", mixedRecords[0].Transport)
	}
	if mixedRecords[1].Transport.Backend != "systemone" || mixedRecords[1].Transport.Model != "guard-clef" || mixedRecords[1].Transport.Timeout != 9*time.Second || !strings.Contains(mixedRecords[1].Transport.Sources["authentication"], "points.guard-reviewer.api-key-env") {
		t.Fatalf("guard-reviewer transport = %+v", mixedRecords[1].Transport)
	}
	if got := utils.RedactSecrets("token=secret-guard-token-value"); strings.Contains(got, "secret-guard-token-value") {
		t.Fatalf("per-point api-key-env secret was not registered for redaction: %q", got)
	}
}

