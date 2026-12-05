package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// maxRunInputResolverContextInputs bounds the inputs one resolver receives.
const maxRunInputResolverContextInputs = 8

// validateRunInputResolverContexts checks each resolver's context-inputs.
// A context input must be another declared input without its own resolver,
// so its value is fixed by the operator or the team default before any
// resolver runs.
func validateRunInputResolverContexts(definitions []RunInputDefinition) error {
	byName := make(map[string]RunInputDefinition, len(definitions))
	for _, definition := range definitions {
		byName[definition.Name] = definition
	}
	for _, definition := range definitions {
		if definition.Resolver == nil {
			continue
		}
		names := definition.Resolver.ContextInputs
		field := "inputs." + definition.Name + ".resolver.context-inputs"
		if len(names) > maxRunInputResolverContextInputs {
			return fmt.Errorf("%s: %d inputs exceed maximum %d", field, len(names), maxRunInputResolverContextInputs)
		}
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			referenced, declared := byName[name]
			switch {
			case name == definition.Name:
				return fmt.Errorf("%s: %q names the resolved input itself", field, name)
			case !declared:
				return fmt.Errorf("%s: %q is not a declared input", field, name)
			case referenced.Resolver != nil:
				return fmt.Errorf("%s: %q has its own resolver", field, name)
			case seen[name]:
				return fmt.Errorf("%s: %q is listed more than once", field, name)
			}
			seen[name] = true
		}
	}
	return nil
}

type runInputResolverContextKey struct{}

// withRunInputResolverContext records the explicit or default canonical value
// of every input without a resolver for the resolvers called with ctx.
func withRunInputResolverContext(ctx context.Context, definitions []RunInputDefinition, explicit map[string]json.RawMessage) context.Context {
	values := make(map[string]json.RawMessage)
	for _, definition := range definitions {
		if definition.Resolver != nil {
			continue
		}
		if value, ok := explicit[definition.Name]; ok {
			values[definition.Name] = slices.Clone(value)
		} else if len(definition.Default) > 0 {
			values[definition.Name] = slices.Clone(definition.Default)
		}
	}
	return context.WithValue(ctx, runInputResolverContextKey{}, values)
}

// runInputResolverContextInputs returns the named context values that have an
// explicit or default value. An input with neither is omitted. It fails when
// a resolver declares context inputs but ctx carries no resolution context,
// so a new resolver call site cannot silently drop the values.
func runInputResolverContextInputs(ctx context.Context, names []string) (map[string]json.RawMessage, error) {
	if len(names) == 0 {
		return nil, nil
	}
	values, ok := ctx.Value(runInputResolverContextKey{}).(map[string]json.RawMessage)
	if !ok {
		return nil, errors.New("resolver context inputs are unavailable outside run input resolution")
	}
	var selected map[string]json.RawMessage
	for _, name := range names {
		value, ok := values[name]
		if !ok {
			continue
		}
		if selected == nil {
			selected = make(map[string]json.RawMessage, len(names))
		}
		selected[name] = slices.Clone(value)
	}
	return selected, nil
}
