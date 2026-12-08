package agent

import (
	"cmp"
	"fmt"
	"maps"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"

	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/execution"
)

func (a *AgentDef) ReasoningEffortForModel(backend, model, fallback string) string {
	target := execution.ExecutionTarget{Backend: execution.CanonicalTargetBackendName(backend), Model: model}
	return cmp.Or(a.ReasoningEffortByModel[target.String()], a.Generation.ReasoningEffort, fallback)
}

func NormalizeReasoningEffortByModel(settings map[string]string) (map[string]string, error) {
	if len(settings) == 0 {
		return nil, nil
	}
	normalized := make(map[string]string, len(settings))
	for raw, effort := range settings {
		selector, err := execution.ParseExecutionSelector(raw)
		if err != nil || selector.Backend == "" || !ValidReasoningEfforts[effort] {
			return nil, fmt.Errorf("reasoning-effort-by-model requires a qualified model and a valid effort, got %q: %q", raw, effort)
		}
		target := execution.ExecutionTarget{Backend: selector.Backend, Model: selector.Model}.String()
		if _, duplicate := normalized[target]; duplicate {
			return nil, fmt.Errorf("reasoning-effort-by-model repeats target %q", target)
		}
		normalized[target] = effort
	}
	return normalized, nil
}

// ReasoningEffortProviderOptions retains the original constructor while
// selecting the option type/key from the immutable transport binding.
func ReasoningEffortProviderOptions(model fantasy.LanguageModel, effort string) fantasy.ProviderOptions {
	return MergeReasoningEffortProviderOptions(model, nil, effort)
}

// MergeReasoningEffortProviderOptions copies the option map and the changed
// provider option struct, preserving all unrelated caller-owned fields.
func MergeReasoningEffortProviderOptions(model fantasy.LanguageModel, existing fantasy.ProviderOptions, effort string) fantasy.ProviderOptions {
	options := maps.Clone(existing)
	if options == nil {
		options = make(fantasy.ProviderOptions)
	}
	value := new(openai.ReasoningEffort(effort))
	if ModelAPIProtocol(model).Effective == config.APIProtocolResponses {
		var responseOptions openai.ResponsesProviderOptions
		if old, ok := options[openai.Name].(*openai.ResponsesProviderOptions); ok && old != nil {
			responseOptions = *old
		}
		responseOptions.ReasoningEffort = value
		options[openai.Name] = &responseOptions
		return options
	}
	name := openaicompat.Name
	if model != nil && model.Provider() != "" {
		name = model.Provider()
	}
	var chatOptions openaicompat.ProviderOptions
	if old, ok := options[name].(*openaicompat.ProviderOptions); ok && old != nil {
		chatOptions = *old
	}
	chatOptions.ReasoningEffort = value
	options[name] = &chatOptions
	return options
}
