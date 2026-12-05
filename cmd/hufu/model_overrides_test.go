package main

import (
	"slices"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/team"
)

func TestApplyCLIModelOverrides_Empty(t *testing.T) {
	// Pre-existing role targets stay intact when no dedicated override is set.
	cfg := agent.TeamConfig{
		Generation:   agent.GenerationParams{},
		SidecarModel: "sidecar-from-yaml",
		GuardModel:   "guard-from-yaml",
	}
	applyCLIModelOverrides(&cfg, ModelCLIOverrides{})

	if cfg.Generation.Model != "" {
		t.Errorf("Generation.Model = %q, want empty", cfg.Generation.Model)
	}
	if cfg.SidecarModel != "sidecar-from-yaml" {
		t.Errorf("SidecarModel = %q, want unchanged %q", cfg.SidecarModel, "sidecar-from-yaml")
	}
	if cfg.GuardModel != "guard-from-yaml" {
		t.Errorf("GuardModel = %q, want unchanged %q", cfg.GuardModel, "guard-from-yaml")
	}
}

func TestApplyCLIModelOverrides_All(t *testing.T) {
	cfg := agent.TeamConfig{
		Generation:   agent.GenerationParams{Model: "from-yaml"},
		SidecarModel: "sidecar-from-yaml",
		GuardModel:   "guard-from-yaml",
	}
	applyCLIModelOverrides(&cfg, ModelCLIOverrides{
		Model:         "cli-model",
		ContextWindow: 65536,
		Temperature:   "0.1",
		MaxTokens:     "8192",
		TopP:          "0.95",
		TopK:          "50",
		SidecarModel:  "cli-sidecar",
		GuardModel:    "cli-guard",
	})

	if cfg.WorkerModel != "cli-model" {
		t.Errorf("WorkerModel = %q, want %q", cfg.WorkerModel, "cli-model")
	}
	if cfg.Generation.Model != "from-yaml" {
		t.Errorf("Generation.Model = %q, want unchanged %q", cfg.Generation.Model, "from-yaml")
	}
	if cfg.Generation.ContextWindow != 65536 {
		t.Errorf("Generation.ContextWindow = %d, want 65536", cfg.Generation.ContextWindow)
	}
	if cfg.Generation.Temperature != "0.1" {
		t.Errorf("Generation.Temperature = %q, want %q", cfg.Generation.Temperature, "0.1")
	}
	if cfg.Generation.MaxTokens != "8192" {
		t.Errorf("Generation.MaxTokens = %q, want %q", cfg.Generation.MaxTokens, "8192")
	}
	if cfg.Generation.TopP != "0.95" {
		t.Errorf("Generation.TopP = %q, want %q", cfg.Generation.TopP, "0.95")
	}
	if cfg.Generation.TopK != "50" {
		t.Errorf("Generation.TopK = %q, want %q", cfg.Generation.TopK, "50")
	}
	if cfg.SidecarModel != "cli-sidecar" {
		t.Errorf("SidecarModel = %q, want %q", cfg.SidecarModel, "cli-sidecar")
	}
	if cfg.GuardModel != "cli-guard" {
		t.Errorf("GuardModel = %q, want %q", cfg.GuardModel, "cli-guard")
	}
}

func TestApplyCLIModelOverrides_Partial(t *testing.T) {
	cfg := agent.TeamConfig{
		Generation:   agent.GenerationParams{Model: "from-yaml", Temperature: "0.7"},
		SidecarModel: "sidecar-from-yaml",
		GuardModel:   "guard-from-yaml",
	}
	// Only --model is set. Role targets and legacy model stay unchanged.
	applyCLIModelOverrides(&cfg, ModelCLIOverrides{Model: "cli-model"})

	if cfg.WorkerModel != "cli-model" {
		t.Errorf("WorkerModel = %q, want %q", cfg.WorkerModel, "cli-model")
	}
	if cfg.Generation.Model != "from-yaml" {
		t.Errorf("Generation.Model = %q, want unchanged %q", cfg.Generation.Model, "from-yaml")
	}
	if cfg.Generation.Temperature != "0.7" {
		t.Errorf("Generation.Temperature = %q, want unchanged %q", cfg.Generation.Temperature, "0.7")
	}
	if cfg.SidecarModel != "sidecar-from-yaml" {
		t.Errorf("SidecarModel = %q, want unchanged %q", cfg.SidecarModel, "sidecar-from-yaml")
	}
	if cfg.GuardModel != "guard-from-yaml" {
		t.Errorf("GuardModel = %q, want unchanged %q", cfg.GuardModel, "guard-from-yaml")
	}
}

func TestApplyCLIGenerationOverridesToAgents_ForcesCLIOverrides(t *testing.T) {
	// A worker CLI override is highest-priority for workers only.
	session := &team.TeamSession{
		Config: agent.TeamConfig{
			ProviderURL: "http://cli-host:11434/v1",
		},
		Agents: map[string]*agent.AgentDef{
			"helper": {
				Name:                   "Helper",
				Generation:             agent.GenerationParams{Model: "agent-own-model", MaxTokens: "4096"},
				ProviderURL:            "",
				ReasoningEffortByModel: map[string]string{"ollama/cli-model": "none"},
			},
			"coordinator": {
				Name:       "coordinator",
				Generation: agent.GenerationParams{Model: "agent-own-model"},
			},
		},
	}

	if err := applyCLIGenerationOverridesToAgents(session, ModelCLIOverrides{
		Model:           "cli-model",
		Temperature:     "0.2",
		MaxTokens:       "4096",
		TopP:            "0.9",
		TopK:            "40",
		ReasoningEffort: "high",
	}); err != nil {
		t.Fatal(err)
	}

	for k, def := range session.Agents {
		if k == "coordinator" {
			if def.Generation.Model != "agent-own-model" {
				t.Errorf("[%s] Generation.Model = %q, want unchanged coordinator model", k, def.Generation.Model)
			}
		} else if def.Generation.Model != "cli-model" {
			t.Errorf("[%s] Generation.Model = %q, want %q", k, def.Generation.Model, "cli-model")
		}
		if def.Generation.Temperature != "0.2" {
			t.Errorf("[%s] Generation.Temperature = %q, want %q", k, def.Generation.Temperature, "0.2")
		}
		if def.Generation.MaxTokens != "4096" {
			t.Errorf("[%s] Generation.MaxTokens = %q, want %q", k, def.Generation.MaxTokens, "4096")
		}
		if def.Generation.TopP != "0.9" {
			t.Errorf("[%s] Generation.TopP = %q, want %q", k, def.Generation.TopP, "0.9")
		}
		if def.Generation.TopK != "40" {
			t.Errorf("[%s] Generation.TopK = %q, want %q", k, def.Generation.TopK, "40")
		}
		if def.Generation.ReasoningEffort != "high" || len(def.ReasoningEffortByModel) != 0 {
			t.Errorf("[%s] Generation.ReasoningEffort = %q, want %q", k, def.Generation.ReasoningEffort, "high")
		}
	}
	// ProviderURL only fills in when the agent has none of its own.
	if session.Agents["helper"].ProviderURL != "http://cli-host:11434/v1" {
		t.Errorf("helper ProviderURL = %q, want team fallback", session.Agents["helper"].ProviderURL)
	}
}

func TestApplyCLIGenerationOverridesToAgents_NoCLIFlagsDoesNotClobber(t *testing.T) {
	// This is the precedence bug from spec.md item 1: without an actual CLI
	// flag, an agent's own frontmatter-configured generation values (e.g. a
	// reviewer's smaller max-tokens) must survive untouched. Team-level
	// defaults reach agents through CreateAgent's own fallback, not by being
	// force-copied here.
	session := &team.TeamSession{
		Config: agent.TeamConfig{
			Generation: agent.GenerationParams{
				Temperature: agent.DefaultTemperature,
				MaxTokens:   agent.DefaultMaxTokens,
				TopP:        agent.DefaultTopP,
			},
		},
		Agents: map[string]*agent.AgentDef{
			"reviewer": {
				Name: "reviewer",
				Generation: agent.GenerationParams{
					Model:     "agent-own-model",
					MaxTokens: "4096",
				},
			},
		},
	}

	if err := applyCLIGenerationOverridesToAgents(session, ModelCLIOverrides{}); err != nil {
		t.Fatal(err)
	}

	reviewer := session.Agents["reviewer"]
	if reviewer.Generation.Model != "agent-own-model" {
		t.Errorf("Generation.Model = %q, want %q (must not clobber)", reviewer.Generation.Model, "agent-own-model")
	}
	if reviewer.Generation.MaxTokens != "4096" {
		t.Errorf("Generation.MaxTokens = %q, want %q (must not clobber with team default %q)", reviewer.Generation.MaxTokens, "4096", agent.DefaultMaxTokens)
	}
}

func TestApplyCLIGenerationOverridesToAgents_ProviderURLDoesNotClobberAgentOwn(t *testing.T) {
	session := &team.TeamSession{
		Config: agent.TeamConfig{ProviderURL: "http://team-host:11434/v1"},
		Agents: map[string]*agent.AgentDef{
			"helper": {Name: "Helper", ProviderURL: "http://agent-own:11434/v1"},
		},
	}

	if err := applyCLIGenerationOverridesToAgents(session, ModelCLIOverrides{}); err != nil {
		t.Fatal(err)
	}

	if got := session.Agents["helper"].ProviderURL; got != "http://agent-own:11434/v1" {
		t.Errorf("ProviderURL = %q, want unchanged %q", got, "http://agent-own:11434/v1")
	}
}

func TestApplyCLIGenerationOverridesToAgents_NilSafe(t *testing.T) {
	// Should not panic, even with worker entries that cannot be resolved.
	if err := applyCLIGenerationOverridesToAgents(nil, ModelCLIOverrides{WorkerModels: []WorkerModelOverride{{Agent: "coder", Target: "A"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestApplyCLIModelOverrides_ModelDoesNotFanOutToSidecarOrGuard(t *testing.T) {
	cfg := agent.TeamConfig{}
	applyCLIModelOverrides(&cfg, ModelCLIOverrides{
		Model: "ollama/qwen3:8b",
		// SidecarModel intentionally empty
	})
	if cfg.SidecarModel != "" || cfg.GuardModel != "" {
		t.Errorf("--model changed auxiliary targets: sidecar=%q guard=%q", cfg.SidecarModel, cfg.GuardModel)
	}
}

func TestApplyCLIModelOverrides_ExplicitSidecarWins(t *testing.T) {
	// When both --model and --sidecar-model are set, explicit
	// --sidecar-model wins; no fallback.
	cfg := agent.TeamConfig{}
	applyCLIModelOverrides(&cfg, ModelCLIOverrides{
		Model:        "ollama/qwen3:8b",
		SidecarModel: "ollama/qwen3:1b",
	})
	if cfg.SidecarModel != "ollama/qwen3:1b" {
		t.Errorf("SidecarModel = %q, want explicit %q", cfg.SidecarModel, "ollama/qwen3:1b")
	}
	if cfg.GuardModel != "" {
		t.Errorf("GuardModel = %q, want unchanged empty target", cfg.GuardModel)
	}
}

func TestApplyCLIModelOverrides_NoModelNoFallback(t *testing.T) {
	// No --model, no --sidecar-model, no --guard-model:
	// everything stays empty (no fallback, no clobber).
	cfg := agent.TeamConfig{}
	applyCLIModelOverrides(&cfg, ModelCLIOverrides{})
	if cfg.SidecarModel != "" {
		t.Errorf("SidecarModel = %q, want empty", cfg.SidecarModel)
	}
	if cfg.GuardModel != "" {
		t.Errorf("GuardModel = %q, want empty", cfg.GuardModel)
	}
}

func TestApplyCLIGenerationOverridesToAgents_ModelSkipsCoordinatorRoles(t *testing.T) {
	tests := []struct {
		name      string
		def       *agent.AgentDef
		wantModel string
	}{
		{name: "worker receives global model", def: &agent.AgentDef{Name: "coder", Role: "worker", Generation: agent.GenerationParams{Model: "own"}}, wantModel: "cli-model"},
		{name: "coordinator role keeps own model", def: &agent.AgentDef{Name: "lead", Role: "coordinator", Generation: agent.GenerationParams{Model: "own"}}, wantModel: "own"},
		{name: "orchestrator role keeps own model", def: &agent.AgentDef{Name: "lead", Role: "orchestrator", Generation: agent.GenerationParams{Model: "own"}}, wantModel: "own"},
		{name: "orchestrator role matches case-insensitively", def: &agent.AgentDef{Name: "lead", Role: " Orchestrator ", Generation: agent.GenerationParams{Model: "own"}}, wantModel: "own"},
		{name: "coordinator name keeps own model", def: &agent.AgentDef{Name: "coordinator", Generation: agent.GenerationParams{Model: "own"}}, wantModel: "own"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session := &team.TeamSession{Agents: map[string]*agent.AgentDef{"agent": tt.def}}
			if err := applyCLIGenerationOverridesToAgents(session, ModelCLIOverrides{Model: "cli-model"}); err != nil {
				t.Fatal(err)
			}
			if got := tt.def.Generation.Model; got != tt.wantModel {
				t.Fatalf("Generation.Model = %q, want %q", got, tt.wantModel)
			}
		})
	}
}

// HF-OMP-000 characterization: -m replaces each worker's primary model but
// keeps its extra-models, so the admitted fan-out topology is
// [override, extras...] rather than a single target. Execution routes only
// define -m as a single candidate for route-bound agents (plan D14).
func TestApplyCLIGenerationOverridesToAgents_ModelKeepsExtraModels(t *testing.T) {
	session := &team.TeamSession{
		Agents: map[string]*agent.AgentDef{
			"worker": {
				Name:        "worker",
				Role:        "worker",
				Generation:  agent.GenerationParams{Model: "ollama/agent-model"},
				ExtraModels: []string{"ollama/extra-a", "ollama/extra-b"},
			},
		},
	}
	if err := applyCLIGenerationOverridesToAgents(session, ModelCLIOverrides{Model: "ollama/cli-model"}); err != nil {
		t.Fatal(err)
	}
	worker := session.Agents["worker"]
	if worker.Generation.Model != "ollama/cli-model" {
		t.Fatalf("worker model = %q, want the -m override", worker.Generation.Model)
	}
	if want := []string{"ollama/extra-a", "ollama/extra-b"}; !slices.Equal(worker.ExtraModels, want) {
		t.Fatalf("worker extra-models = %q, want %q unchanged by -m", worker.ExtraModels, want)
	}
}
