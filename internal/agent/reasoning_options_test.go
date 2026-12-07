package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
)

type namedLanguageModel struct {
	fantasy.LanguageModel
	name string
}

func (m namedLanguageModel) Provider() string { return m.name }

func TestReasoningEffortByModel(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings map[string]string
		invalid  bool
	}{
		{name: "qualified", settings: map[string]string{"local/vendor/model:tag": "none"}},
		{name: "bare", settings: map[string]string{"model": "none"}, invalid: true},
		{name: "invalid effort", settings: map[string]string{"ollama/model": "disabled"}, invalid: true},
		{name: "duplicate alias", settings: map[string]string{"ollama/model": "low", "local/model": "none"}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := NormalizeReasoningEffortByModel(tc.settings)
			if (err != nil) != tc.invalid {
				t.Fatalf("normalization error = %v", err)
			}
			if tc.invalid {
				return
			}
			worker := AgentDef{Generation: GenerationParams{ReasoningEffort: "low"}, ReasoningEffortByModel: settings}
			if actual := worker.ReasoningEffortForModel("local", "vendor/model:tag", "high"); actual != "none" {
				t.Errorf("matching worker effort = %q, want none", actual)
			}
			other := AgentDef{Generation: GenerationParams{ReasoningEffort: "medium"}}
			if actual := other.ReasoningEffortForModel("ollama", "vendor/model:tag", "high"); actual != "medium" {
				t.Errorf("other worker effort = %q, want medium", actual)
			}
			if actual := worker.ReasoningEffortForModel("custom", "vendor/model:tag", "high"); actual != "low" {
				t.Errorf("different backend effort = %q, want low", actual)
			}
			if actual := (&AgentDef{}).ReasoningEffortForModel("ollama", "vendor/model:tag", "high"); actual != "high" {
				t.Errorf("fallback effort = %q, want high", actual)
			}
		})
	}
}

func TestReasoningEffortProviderOptionsKeysByProviderName(t *testing.T) {
	cases := []struct {
		name  string
		model fantasy.LanguageModel
		want  string
	}{
		{name: "configured provider name", model: namedLanguageModel{name: "local"}, want: "local"},
		{name: "nil model falls back", model: nil, want: openaicompat.Name},
		{name: "empty provider falls back", model: namedLanguageModel{}, want: openaicompat.Name},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := ReasoningEffortProviderOptions(tc.model, "none")
			value, ok := opts[tc.want].(*openaicompat.ProviderOptions)
			if !ok || len(opts) != 1 || value.ReasoningEffort == nil || *value.ReasoningEffort != openai.ReasoningEffortNone {
				t.Fatalf("options = %#v, want one entry under %q with effort none", opts, tc.want)
			}
		})
	}
}

// TestReasoningEffortReachesOpenAICompatibleRequest pins the end-to-end
// contract: with a provider named "local" the effort must appear in the
// request body, which openaicompat.NewProviderOptions alone never achieved.
func TestReasoningEffortReachesOpenAICompatibleRequest(t *testing.T) {
	var mu sync.Mutex
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(raw, &body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	provider, err := newOpenAICompatProvider(server.URL, "key", "local", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	model, err := provider.LanguageModel(context.Background(), "m")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = model.Generate(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}, ProviderOptions: ReasoningEffortProviderOptions(model, "none")}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if body["reasoning_effort"] != "none" {
		t.Fatalf("request body = %v, want reasoning_effort none", body)
	}
}
