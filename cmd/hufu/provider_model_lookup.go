package main

import (
	"context"

	"github.com/kjelly/hufu/internal/agent"
)

// providerModelPresence is what a provider says about one model that its
// model list omits. A list is not authoritative: Ollama serves cloud models
// that /models never enumerates.
type providerModelPresence int

const (
	// providerModelMissing means the provider answered that it has no such model.
	providerModelMissing providerModelPresence = iota
	// providerModelServed means the provider described the model by name.
	providerModelServed
	// providerModelUnconfirmed means the provider gave no usable answer.
	providerModelUnconfirmed
)

// lookupProviderModel asks the provider to describe one model through the
// same OpenAI-compatible retrieve request that run startup uses, so doctor and
// a run agree about a model. It generates nothing and spends no model quota.
// Only the outcome leaves this function, so URLs, credentials and response
// bodies cannot reach a report.
func lookupProviderModel(ctx context.Context, providerURL, apiKey, model string) providerModelPresence {
	provider, err := agent.NewOpenAICompatibleProvider(providerURL, apiKey, "doctor")
	if err != nil {
		return providerModelUnconfirmed
	}
	exists, err := provider.ModelExists(ctx, model)
	switch {
	case err != nil:
		return providerModelUnconfirmed
	case exists:
		return providerModelServed
	default:
		return providerModelMissing
	}
}

// providerModelLookup returns a lookup bound to one provider that asks about
// each model at most once, since several roles usually share a target.
func providerModelLookup(ctx context.Context, providerURL, apiKey string) func(string) providerModelPresence {
	seen := map[string]providerModelPresence{}
	return func(model string) providerModelPresence {
		if presence, ok := seen[model]; ok {
			return presence
		}
		presence := lookupProviderModel(ctx, providerURL, apiKey, model)
		seen[model] = presence
		return presence
	}
}
