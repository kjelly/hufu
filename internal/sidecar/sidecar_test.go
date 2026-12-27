package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/decisionrt"
	"github.com/kjelly/hufu/internal/tools"
)

type usageAgent struct{}

type deadlineSummaryAgent struct {
	usageAgent
	deadline time.Time
	wait     bool
}

func (a *deadlineSummaryAgent) Generate(ctx context.Context, call fantasy.AgentCall) (*fantasy.AgentResult, error) {
	a.deadline, _ = ctx.Deadline()
	if a.wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return a.usageAgent.Generate(ctx, call)
}

func TestAuxiliaryTextSummariesAreBoundedAndTimeoutKeepsSource(t *testing.T) {
	for _, method := range []string{"compact", "summarize"} {
		for _, expire := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/expire=%t", method, expire), func(t *testing.T) {
				ag := &deadlineSummaryAgent{wait: expire}
				s := &Sidecar{agent: ag}
				ctx := t.Context()
				if expire {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Millisecond)
					defer cancel()
				}
				text := strings.Repeat("original information ", 150)
				var got string
				var err error
				if method == "compact" {
					got, err = s.Compact(ctx, text, "condense")
				} else {
					got, err = s.Summarize(ctx, text, 4000)
				}
				if err != nil || (expire && got != text) || (!expire && got != "ok") {
					t.Fatalf("summary=%q err=%v", got, err)
				}
				if ag.deadline.IsZero() || time.Until(ag.deadline) > auxiliarySummaryTimeout {
					t.Fatal("auxiliary text summary did not inherit a bounded deadline")
				}
			})
		}
	}
}

func (usageAgent) Generate(context.Context, fantasy.AgentCall) (*fantasy.AgentResult, error) {
	return &fantasy.AgentResult{
		TotalUsage: fantasy.Usage{TotalTokens: 23},
		Response: fantasy.Response{Content: fantasy.ResponseContent{
			fantasy.TextContent{Text: "ok"},
		}},
	}, nil
}

func (usageAgent) Stream(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
	return nil, nil
}

type errorAgent struct{ err error }

type boundSnapshotKey struct{}

type sidecarRecordingLanguageModel struct {
	fantasy.LanguageModel
	calls    int
	lastCall fantasy.Call
}

func (m *sidecarRecordingLanguageModel) Generate(_ context.Context, call fantasy.Call) (*fantasy.Response, error) {
	m.calls++
	m.lastCall = call
	return &fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: "ok"}}}, nil
}

func (m *sidecarRecordingLanguageModel) Provider() string { return "test-provider" }

func (m *sidecarRecordingLanguageModel) Model() string { return "test-model" }

type sidecarRecordingAdmission struct {
	contexts []agent.ProviderAdmissionContext
}

func (a *sidecarRecordingAdmission) AdmitProviderRequest(_ context.Context, request agent.ProviderRequest) error {
	a.contexts = append(a.contexts, request.AdmissionContext)
	return nil
}

func (a errorAgent) Generate(context.Context, fantasy.AgentCall) (*fantasy.AgentResult, error) {
	return nil, a.err
}

func (a errorAgent) Stream(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
	return nil, a.err
}

func TestGenerateNotifiesUsageObserver(t *testing.T) {
	s := &Sidecar{agent: usageAgent{}}
	var observed int64
	s.SetUsageObserver(func(result *fantasy.AgentResult) {
		observed = result.TotalUsage.TotalTokens
	})

	got, err := s.generate(context.Background(), "prompt", ClassifierProfile)
	if err != nil {
		t.Fatalf("generate() error = %v", err)
	}
	if got != "ok" {
		t.Fatalf("generate() = %q, want %q", got, "ok")
	}
	if observed != 23 {
		t.Fatalf("observer saw %d tokens, want 23", observed)
	}
}

func TestDecodeRouteClassificationRequiresStrictSchema(t *testing.T) {
	got, err := decodeRouteClassification(`{"route":"FAST","confidence":0.9,"reason":"one bounded task"}`)
	if err != nil {
		t.Fatalf("decode valid classification: %v", err)
	}
	if got.Route != "fast" || got.Confidence != 0.9 || got.Reason != "one bounded task" {
		t.Fatalf("classification = %#v", got)
	}

	invalid := []string{
		`{"route":"fast","reason":"missing confidence"}`,
		`{"route":"fast","confidence":1.1,"reason":"out of range"}`,
		`{"route":"maybe","confidence":0.5,"reason":"invalid enum"}`,
		`{"route":"team","confidence":0.8,"reason":""}`,
		`{"route":"team","confidence":0.8,"reason":"ok","extra":true}`,
		`{"route":"team","confidence":0.8,"reason":"ok"} {}`,
	}
	for _, raw := range invalid {
		if _, err := decodeRouteClassification(raw); err == nil {
			t.Errorf("decodeRouteClassification(%s) unexpectedly succeeded", raw)
		}
	}
}

func TestDecodeTeamSelectionRequiresStrictSchema(t *testing.T) {
	got, err := decodeTeamSelection(`{"team":"docs","confidence":0.75,"reason":"documentation task"}`)
	if err != nil {
		t.Fatalf("decode valid team selection: %v", err)
	}
	if got.Team != "docs" || got.Confidence != 0.75 {
		t.Fatalf("selection = %#v", got)
	}
	for _, raw := range []string{
		`"docs"`,
		`{"team":"docs","confidence":0.75}`,
		`{"team":"docs","confidence":-0.1,"reason":"invalid"}`,
		`{"team":"docs","confidence":0.75,"reason":"ok","extra":true}`,
	} {
		if _, err := decodeTeamSelection(raw); err == nil {
			t.Errorf("decodeTeamSelection(%s) unexpectedly succeeded", raw)
		}
	}
}

func TestMatchTeamDeclinesUnsupportedSelection(t *testing.T) {
	s := &Sidecar{}
	s.SetDecisionExecutor(func(context.Context, DecisionInvocation) (decisionrt.Result, error) {
		return decisionrt.Result{Status: decisionrt.StatusDecided, Value: decisionrt.Value{Choice: "none"}}, nil
	})
	name, err := s.MatchTeam(t.Context(), "ambiguous", []TeamSummary{{Name: "docs"}, {Name: "infra"}})
	if err != nil || name != "" {
		t.Fatalf("selection=%q error=%v", name, err)
	}
}

func TestGenerateNotifiesErrorObserverOnlyForFailedGeneration(t *testing.T) {
	var observed []error
	observe := func(_ context.Context, err error) { observed = append(observed, err) }

	success := &Sidecar{agent: usageAgent{}}
	success.SetErrorObserver(observe)
	if _, err := success.generate(t.Context(), "prompt", ClassifierProfile); err != nil {
		t.Fatal(err)
	}
	if len(observed) != 0 {
		t.Fatalf("successful generation notified errors = %d, want zero", len(observed))
	}

	failure := errors.New("provider rejected request")
	failed := &Sidecar{agent: errorAgent{err: failure}}
	failed.SetErrorObserver(observe)
	if _, err := failed.generate(t.Context(), "prompt", ClassifierProfile); !errors.Is(err, failure) {
		t.Fatalf("failed generation error = %v, want %v", err, failure)
	}
	if len(observed) != 1 || !errors.Is(observed[0], failure) {
		t.Fatalf("failed generation notifications = %v, want one provider error", observed)
	}
}

type cancelingErrorAgent struct {
	cancel context.CancelFunc
	err    error
}

func (a cancelingErrorAgent) Generate(ctx context.Context, _ fantasy.AgentCall) (*fantasy.AgentResult, error) {
	a.cancel()
	return nil, a.err
}

func (a cancelingErrorAgent) Stream(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
	return nil, a.err
}

func TestGenerateErrorObserverReceivesCanceledGenerationContext(t *testing.T) {
	type contextMarkerKey struct{}
	providerErr := errors.New("provider rejected request")
	parent, cancel := context.WithCancel(t.Context())
	parent = context.WithValue(parent, contextMarkerKey{}, "generation")

	var observed context.Context
	s := &Sidecar{agent: cancelingErrorAgent{cancel: cancel, err: providerErr}}
	s.SetErrorObserver(func(ctx context.Context, err error) {
		if !errors.Is(err, providerErr) {
			t.Errorf("observer error = %v, want provider error", err)
		}
		observed = ctx
	})

	if _, err := s.generate(parent, "prompt", ClassifierProfile); !errors.Is(err, providerErr) {
		t.Fatalf("generate() error = %v, want provider error", err)
	}
	if observed == nil {
		t.Fatal("error observer did not receive generation context")
	}
	if !errors.Is(observed.Err(), context.Canceled) {
		t.Fatalf("observer context error = %v, want context cancellation", observed.Err())
	}
	if got := observed.Value(contextMarkerKey{}); got != "generation" {
		t.Fatalf("observer context marker = %v, want generation", got)
	}
}

func TestCompactStructuredTransientUsesProjectionHookWithoutDurableEffects(t *testing.T) {
	capture := &callCapturingAgent{response: "ok"}
	s := &Sidecar{agent: capture}
	var observed int
	s.SetUsageObserver(func(*fantasy.AgentResult) {
		observed++
	})
	mutations := struct {
		manifests  int
		sessions   int
		events     int
		selections int
		metrics    int
	}{}
	s.SetPromptPreparer(func(_ context.Context, _, prompt string) (string, error) {
		mutations.manifests++
		mutations.sessions++
		mutations.events++
		mutations.selections++
		mutations.metrics++
		return "prepared: " + prompt, nil
	})
	s.SetProjectionPromptPreparer(func(_ context.Context, _, prompt string) (string, error) {
		return "projection-prepared: " + prompt, nil
	})

	if _, err := s.CompactStructuredTransient(context.Background(), "history", "", "goal"); err != nil {
		t.Fatalf("transient compaction error = %v", err)
	}
	if observed != 0 {
		t.Fatalf("transient compaction notified observer %d times, want 0", observed)
	}
	if mutations.manifests != 0 || mutations.sessions != 0 || mutations.events != 0 || mutations.selections != 0 || mutations.metrics != 0 {
		t.Fatalf("transient compaction mutated durable projection state: %+v", mutations)
	}
	if !strings.HasPrefix(capture.captured.Prompt, "projection-prepared: ") {
		t.Fatalf("transient compaction prompt was not projection-prepared: %q", capture.captured.Prompt)
	}
	if _, err := s.CompactStructured(context.Background(), "history", "", "goal"); err != nil {
		t.Fatalf("durable compaction error = %v", err)
	}
	if observed != 1 {
		t.Fatalf("durable compaction notified observer %d times, want 1", observed)
	}
	if mutations.manifests != 1 || mutations.sessions != 1 || mutations.events != 1 || mutations.selections != 1 || mutations.metrics != 1 {
		t.Fatalf("durable compaction did not use the normal prompt-preparation boundary: %+v", mutations)
	}
	if !strings.HasPrefix(capture.captured.Prompt, "prepared: ") {
		t.Fatalf("durable compaction prompt was not prepared: %q", capture.captured.Prompt)
	}
}

func TestCompactStructuredTransientBindsBeforeProjectionPreparation(t *testing.T) {
	capture := &callCapturingAgent{response: "ok"}
	s := &Sidecar{agent: capture, modelID: "bound-sidecar"}
	s.SetInvocationBinder(func(ctx context.Context, modelID string) (context.Context, agent.ProviderAdmissionContext, error) {
		if modelID != "bound-sidecar" {
			t.Fatalf("binder model = %q, want bound-sidecar", modelID)
		}
		ctx = context.WithValue(ctx, boundSnapshotKey{}, true)
		return ctx, agent.ProviderAdmissionContext{ModelID: modelID, Bound: true}, nil
	})
	s.SetProjectionPromptPreparer(func(ctx context.Context, _, prompt string) (string, error) {
		if got, _ := ctx.Value(boundSnapshotKey{}).(bool); !got {
			t.Fatal("projection preparation ran before invocation binding")
		}
		return "compiled: " + prompt, nil
	})

	if _, err := s.CompactStructuredTransient(t.Context(), "history", "", "goal"); err != nil {
		t.Fatalf("transient compaction error = %v", err)
	}
	if !strings.HasPrefix(capture.captured.Prompt, "compiled: ") {
		t.Fatalf("transient prompt = %q, want compiled prompt", capture.captured.Prompt)
	}
}

func TestGenerateRebindsCachedLanguageModelForInvocation(t *testing.T) {
	b0 := agent.ProviderAdmissionContext{
		ModelID:             "sidecar-model",
		ProviderIdentity:    "provider-b0",
		ProviderBaseURL:     "https://b0.example/v1",
		Bound:               true,
		ContextWindow:       4_096,
		MaxOutputTokens:     256,
		SafetyMarginTokens:  64,
		ContextWindowSource: "provider_runtime",
	}
	b1 := agent.ProviderAdmissionContext{
		ModelID:             "sidecar-model",
		ProviderIdentity:    "provider-b1",
		ProviderBaseURL:     "https://b1.example/v1",
		Bound:               true,
		ContextWindow:       8_192,
		MaxOutputTokens:     512,
		SafetyMarginTokens:  128,
		ContextWindowSource: "provider_runtime",
	}
	underlying := &sidecarRecordingLanguageModel{}
	admission := &sidecarRecordingAdmission{}
	cached := agent.NewAdmittedLanguageModelWithContext("sidecar-model", underlying, admission, b0)
	s := &Sidecar{
		agent:            fantasy.NewAgent(cached),
		languageModel:    underlying,
		modelID:          "sidecar-model",
		requestAdmission: admission,
		admissionContext: b0,
	}
	var prepared agent.ProviderAdmissionContext
	s.SetInvocationBinder(func(ctx context.Context, modelID string) (context.Context, agent.ProviderAdmissionContext, error) {
		if modelID != "sidecar-model" {
			t.Fatalf("binder model = %q, want sidecar-model", modelID)
		}
		return ctx, b1, nil
	})
	s.SetPromptPreparer(func(ctx context.Context, _, prompt string) (string, error) {
		var ok bool
		prepared, ok = InvocationAdmissionContextFromContext(ctx)
		if !ok {
			t.Fatal("prompt preparation did not receive an invocation admission context")
		}
		return prompt, nil
	})
	var requestPurpose string
	s.SetRequestPreparer(func(ctx context.Context, purpose string, messages []fantasy.Message, _ []fantasy.AgentTool, _ int) (context.Context, fantasy.PrepareStepResult, error) {
		requestPurpose = purpose
		return ctx, fantasy.PrepareStepResult{Messages: messages}, nil
	})

	if _, err := s.generate(WithPurpose(t.Context(), "skill_matcher"), "prompt", ClassifierProfile); err != nil {
		t.Fatalf("generate() error = %v", err)
	}
	if underlying.calls != 1 {
		t.Fatalf("underlying language model calls = %d, want 1", underlying.calls)
	}
	if prepared != b1 {
		t.Fatalf("prompt preparation context = %#v, want B1 %#v", prepared, b1)
	}
	if len(admission.contexts) != 1 || admission.contexts[0] != b1 {
		t.Fatalf("admission contexts = %#v, want one B1 context %#v", admission.contexts, b1)
	}
	if requestPurpose != "skill_matcher" {
		t.Fatalf("request preparation purpose = %q, want exact invocation purpose", requestPurpose)
	}
}

type callCapturingAgent struct {
	captured     fantasy.AgentCall
	response     string
	finishReason fantasy.FinishReason
}

func (a *callCapturingAgent) Generate(_ context.Context, call fantasy.AgentCall) (*fantasy.AgentResult, error) {
	a.captured = call
	return &fantasy.AgentResult{
		Response: fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: a.response}}, FinishReason: a.finishReason},
	}, nil
}

func (a *callCapturingAgent) Stream(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
	return nil, nil
}

func TestGenerateAppliesProfile(t *testing.T) {
	capture := &callCapturingAgent{response: "ok"}
	s := &Sidecar{agent: capture}

	if _, err := s.generate(context.Background(), "prompt", CompactorProfile); err != nil {
		t.Fatalf("generate() error = %v", err)
	}
	if capture.captured.MaxOutputTokens == nil || *capture.captured.MaxOutputTokens != CompactorProfile.MaxOutputTokens {
		t.Errorf("MaxOutputTokens = %v, want %d", capture.captured.MaxOutputTokens, CompactorProfile.MaxOutputTokens)
	}
	if capture.captured.Temperature == nil || *capture.captured.Temperature != CompactorProfile.Temperature {
		t.Errorf("Temperature = %v, want %g", capture.captured.Temperature, CompactorProfile.Temperature)
	}
	if capture.captured.ProviderOptions == nil {
		t.Error("ProviderOptions not set for a profile with a reasoning effort")
	}
}

func TestGenerateProvidesProfileOutputReservationToInvocationBinder(t *testing.T) {
	capture := &callCapturingAgent{response: "ok"}
	s := &Sidecar{agent: capture, modelID: "profile-bound-sidecar"}
	reservations := make([]int, 0, 3)
	s.SetInvocationBinder(func(ctx context.Context, modelID string) (context.Context, agent.ProviderAdmissionContext, error) {
		if modelID != "profile-bound-sidecar" {
			t.Fatalf("binder model = %q, want profile-bound-sidecar", modelID)
		}
		reservation, ok := OutputReservationFromContext(ctx)
		if !ok {
			t.Fatal("invocation binder did not receive an output reservation")
		}
		reservations = append(reservations, reservation)
		return ctx, agent.ProviderAdmissionContext{ModelID: modelID, Bound: true, ContextWindow: 100_000}, nil
	})
	for _, profile := range []Profile{ClassifierProfile, CompactorProfile, JudgeProfile} {
		if _, err := s.generate(t.Context(), "prompt", profile); err != nil {
			t.Fatalf("generate(%+v) error = %v", profile, err)
		}
	}
	want := []int{int(ClassifierProfile.MaxOutputTokens), int(CompactorProfile.MaxOutputTokens), int(JudgeProfile.MaxOutputTokens)}
	if !slices.Equal(reservations, want) {
		t.Fatalf("binder output reservations = %v, want %v", reservations, want)
	}
}

func TestExecuteDefaultsToClassifierProfile(t *testing.T) {
	capture := &callCapturingAgent{response: "ok"}
	s := &Sidecar{agent: capture}

	if _, err := s.Execute(context.Background(), "task"); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if capture.captured.MaxOutputTokens == nil || *capture.captured.MaxOutputTokens != ClassifierProfile.MaxOutputTokens {
		t.Errorf("Execute MaxOutputTokens = %v, want ClassifierProfile's %d", capture.captured.MaxOutputTokens, ClassifierProfile.MaxOutputTokens)
	}
}

func TestExecuteProfileOverridesDefault(t *testing.T) {
	capture := &callCapturingAgent{response: "ok"}
	s := &Sidecar{agent: capture}

	if _, err := s.ExecuteProfile(context.Background(), "task", JudgeProfile); err != nil {
		t.Fatalf("ExecuteProfile() error = %v", err)
	}
	if capture.captured.MaxOutputTokens == nil || *capture.captured.MaxOutputTokens != JudgeProfile.MaxOutputTokens {
		t.Errorf("ExecuteProfile MaxOutputTokens = %v, want JudgeProfile's %d", capture.captured.MaxOutputTokens, JudgeProfile.MaxOutputTokens)
	}
}

func TestDecisionProfilePreservesEvidenceAndBoundsInput(t *testing.T) {
	capture := &callCapturingAgent{response: `{"token":"A0"}`}
	s := &Sidecar{agent: capture}
	prompt := strings.Repeat("e", DecisionProfile.InputRuneLimit())
	if _, err := s.ExecuteProfile(t.Context(), prompt, DecisionProfile); err != nil {
		t.Fatal(err)
	}
	if capture.captured.Prompt != prompt {
		t.Fatal("decision evidence was changed")
	}
	capture.captured = fantasy.AgentCall{}
	if _, err := s.ExecuteProfile(t.Context(), prompt+"x", DecisionProfile); err == nil {
		t.Fatal("oversized decision context accepted")
	}
	if capture.captured.MaxOutputTokens != nil {
		t.Fatal("oversized context reached provider")
	}
}

func TestExecuteProfileRejectsTokenLimitedStructuredOutput(t *testing.T) {
	for _, text := range []string{`{"checks":`, `{"checks":[]}`, ""} {
		t.Run(text, func(t *testing.T) {
			capture := &callCapturingAgent{response: text, finishReason: fantasy.FinishReasonLength}
			s := &Sidecar{agent: capture}
			calls := 0
			s.SetUsageObserver(func(*fantasy.AgentResult) { calls++ })
			output, err := s.ExecuteProfile(t.Context(), "Return structured JSON", Profile{MaxOutputTokens: 32, RequireCompleteOutput: true})
			var incomplete *IncompleteOutputError
			if !errors.Is(err, ErrIncompleteOutput) || !errors.As(err, &incomplete) || incomplete.ReservedTokens != 32 || incomplete.ResponseBytes != len(text) {
				t.Fatalf("missing incomplete-output metadata: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "truncated by provider token limit") || !strings.Contains(err.Error(), "reserved=32") || output != "" || calls != 1 {
				t.Fatalf("partial structured output accepted, retried, or uncharged: output=%q err=%v calls=%d", output, err, calls)
			}
			capture.finishReason = fantasy.FinishReasonStop
			output, err = s.ExecuteProfile(t.Context(), "Return structured JSON", Profile{MaxOutputTokens: 32, RequireCompleteOutput: true})
			if err != nil || output != text {
				t.Fatalf("normal stop altered: %q %v", output, err)
			}
		})
	}
}

func TestExecuteProfileRejectsOversizedStructuredInputWithoutCallingModel(t *testing.T) {
	capture := &callCapturingAgent{response: "ok"}
	s := &Sidecar{agent: capture}
	profile := Profile{MaxOutputTokens: 32, MaxInputRunes: 8, ReasoningEffort: "none"}

	if _, err := s.ExecuteProfile(t.Context(), `{"evidence":"must remain valid"}`, profile); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("ExecuteProfile() error = %v, want explicit size rejection", err)
	}
	if capture.captured.Prompt != "" {
		t.Fatalf("oversized structured input reached the model as %q", capture.captured.Prompt)
	}
}

type mockAgent struct {
	response string
	err      error
}

func (m *mockAgent) Generate(ctx context.Context, call interface{}) (interface{}, error) {
	return m, m.err
}

func TestMatchSkillsUsesOneTypedDecisionPerSkill(t *testing.T) {
	skills := []SkillSummary{{Name: "review", Description: strings.Repeat("evidence", 100)}, {Name: "commit", Description: "Commit changes"}}
	calls := 0
	s := &Sidecar{}
	s.SetDecisionExecutor(func(_ context.Context, in DecisionInvocation) (decisionrt.Result, error) {
		calls++
		raw, _ := json.Marshal(in.Input)
		if !strings.Contains(string(raw), skills[0].Description) {
			t.Fatal("candidate description truncated")
		}
		choice := "relevant"
		if calls == 2 {
			choice = "irrelevant"
		}
		return decisionrt.Result{Status: decisionrt.StatusDecided, Value: decisionrt.Value{Choice: choice}}, nil
	})
	names, err := s.MatchSkills(t.Context(), "review", skills)
	if err != nil || calls != 2 || len(names) != 1 || names[0] != "review" {
		t.Fatalf("names=%v calls=%d error=%v", names, calls, err)
	}
	s.SetDecisionExecutor(func(context.Context, DecisionInvocation) (decisionrt.Result, error) {
		return decisionrt.Result{Status: decisionrt.StatusAbstained}, nil
	})
	if _, err := s.MatchSkills(t.Context(), "review", skills); err == nil {
		t.Fatal("abstention accepted")
	}
}

func TestSelectAgentRequiresAuthorizedTypedSelection(t *testing.T) {
	candidates := []TeamSummary{{Name: "reviewer"}, {Name: "writer"}}
	for _, test := range []struct {
		choice, want string
		wantErr      bool
	}{{"candidate_0", "reviewer", false}, {"none", "", false}, {"invented", "", true}} {
		s := &Sidecar{}
		s.SetDecisionExecutor(func(context.Context, DecisionInvocation) (decisionrt.Result, error) {
			return decisionrt.Result{Status: decisionrt.StatusDecided, Value: decisionrt.Value{Choice: test.choice}}, nil
		})
		selection, err := s.SelectAgent(t.Context(), "review", candidates)
		if (err != nil) != test.wantErr || selection.Agent != test.want {
			t.Fatalf("selection=%#v error=%v", selection, err)
		}
	}
}

func TestNormalizeAskUserSelection(t *testing.T) {
	opts := []tools.AskUserTUIOption{
		{Label: "Keep", Value: "keep"},
		{Label: "Remove", Value: "remove"},
	}

	resp, ok := normalizeAskUserSelection(tools.AskUserResponse{Answers: []string{"Remove"}}, opts, "single_choice", false)
	if !ok {
		t.Fatal("expected label-based selection to normalize")
	}
	if len(resp.Answers) != 1 || resp.Answers[0] != "remove" {
		t.Fatalf("unexpected normalized answers: %+v", resp.Answers)
	}

	resp, ok = normalizeAskUserSelection(tools.AskUserResponse{Answers: []string{"2"}}, opts, "single_choice", false)
	if !ok {
		t.Fatal("expected numeric selection to normalize")
	}
	if len(resp.Answers) != 1 || resp.Answers[0] != "remove" {
		t.Fatalf("unexpected normalized numeric answer: %+v", resp.Answers)
	}

	resp, ok = normalizeAskUserSelection(tools.AskUserResponse{Free: "custom"}, opts, "mixed", true)
	if !ok {
		t.Fatal("expected free-text fallback to normalize when allowed")
	}
	if resp.Free != "custom" {
		t.Fatalf("unexpected free text: %q", resp.Free)
	}
}

func TestParseReviewToolCallResponse(t *testing.T) {
	tests := []struct {
		name         string
		response     string
		wantApproved bool
		wantReason   string
		wantErr      bool
	}{
		{
			name:         "approved true",
			response:     `{"approved": true, "reason": ""}`,
			wantApproved: true,
			wantReason:   "",
			wantErr:      false,
		},
		{
			name:         "approved false with reason",
			response:     `{"approved": false, "reason": "violates rule: no sudo"}`,
			wantApproved: false,
			wantReason:   "violates rule: no sudo",
			wantErr:      false,
		},
		{
			name:         "JSON in code block",
			response:     "```json\n{\"approved\": false, \"reason\": \"rm -rf\"}\n```",
			wantApproved: false,
			wantReason:   "rm -rf",
			wantErr:      false,
		},
		{
			name:     "invalid JSON",
			response: "not json",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseReviewToolCallResponse(tt.response)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseReviewToolCallResponse() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil {
				return
			}
			if result.Approved != tt.wantApproved {
				t.Errorf("Approved = %v, want %v", result.Approved, tt.wantApproved)
			}
			if result.Reason != tt.wantReason {
				t.Errorf("Reason = %q, want %q", result.Reason, tt.wantReason)
			}
		})
	}
}

type protocolProfileModel struct{ fantasy.LanguageModel }

func (protocolProfileModel) APIProtocol() agent.APIProtocolResolution {
	resolution, _ := agent.ResolveAPIProtocol("responses")
	return resolution
}

func TestProfilePreservesResponsesOptions(t *testing.T) {
	old := &openai.ResponsesProviderOptions{Store: new(false), ReasoningSummary: new("auto")}
	call := fantasy.AgentCall{ProviderOptions: fantasy.ProviderOptions{openai.Name: old}}
	profile := Profile{ReasoningEffort: "medium"}
	profile.apply(&call, protocolProfileModel{})
	options, ok := call.ProviderOptions[openai.Name].(*openai.ResponsesProviderOptions)
	if !ok || options == old || old.ReasoningEffort != nil || options.ReasoningEffort == nil || *options.ReasoningEffort != openai.ReasoningEffortMedium || options.ReasoningSummary != old.ReasoningSummary || options.Store != old.Store {
		t.Fatalf("options=%+v original=%+v", options, old)
	}
}

func TestCompactorRequiresCompleteOutput(t *testing.T) {
	const summary = `{"goal":"review"}`
	source := strings.Repeat("source ", 100) + "keep evidence E7"
	for _, reason := range []fantasy.FinishReason{fantasy.FinishReasonStop, fantasy.FinishReasonLength} {
		t.Run(string(reason), func(t *testing.T) {
			capture := &callCapturingAgent{response: summary, finishReason: reason}
			s := &Sidecar{agent: capture}
			s.SetProjectionPromptPreparer(func(_ context.Context, _, prompt string) (string, error) {
				return prompt, nil
			})
			observed := 0
			s.SetUsageObserver(func(*fantasy.AgentResult) { observed++ })
			want := summary
			if reason == fantasy.FinishReasonLength {
				want = source
			}
			if got, err := s.Summarize(t.Context(), source, 100); err != nil || got != want {
				t.Errorf("Summarize returned %q, %v", got, err)
			}
			for _, compact := range []func(context.Context, string, string, string) (string, error){s.CompactStructured, s.CompactStructuredTransient} {
				got, err := compact(t.Context(), source, "", "review")
				if reason == fantasy.FinishReasonLength {
					var incomplete *IncompleteOutputError
					if got != "" || !errors.As(err, &incomplete) || incomplete.ReservedTokens != 4096 {
						t.Errorf("expected incomplete output, got %q, %v", got, err)
					}
				} else if err != nil || got != summary {
					t.Errorf("expected complete summary, got %q, %v", got, err)
				}
			}
			if observed != 2 {
				t.Errorf("got %d durable observations, want 2", observed)
			}
		})
	}
}
