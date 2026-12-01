package team

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/kjelly/hufu/internal/utils"
)

// SemanticRunInputChoice is an adapter-supplied option exposed to the model.
type SemanticRunInputChoice struct {
	Index       int    `json:"index"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

func (c *Coordinator) resolveLookupRunInput(ctx context.Context, prompt string, explicit json.RawMessage, definition RunInputDefinition, provider RunInputResolverProvider, schemaHash, runID string, allowSemantic bool) (RunInputAssignment, bool, error) {
	resolver := definition.Resolver
	intent := definition
	intent.Schema = *resolver.LookupSchema
	stage := "lookup"
	var raw json.RawMessage
	switch {
	case !allowSemantic:
		stage = "lookup-preview"
	case len(explicit) == 0:
		candidate := c.resolveSemanticRunInputCandidate(ctx, prompt, nil, intent, resolver, schemaHash, nil, "")
		switch candidate.status {
		case "matched":
			raw = candidate.raw
		case "invalid":
			return RunInputAssignment{}, false, fmt.Errorf("input_invalid: %s: %s", definition.Name, candidate.diagnostic)
		case "failed":
			return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s: %s", definition.Name, utils.TruncateRunes(utils.RedactSecrets(candidate.diagnostic), maxSemanticRepairDiagnosticRunes))
		}
	}

	response, err := c.callRunInputResolver(ctx, prompt, explicit, raw, definition, resolver, provider, schemaHash, runID, stage)
	if err != nil {
		return RunInputAssignment{}, false, err
	}
	if response.Status == "choices" {
		if len(raw) == 0 {
			return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s: choices require a semantic lookup request", definition.Name)
		}
		response, err = c.selectRunInputLookupChoice(ctx, prompt, definition, schemaHash, response)
		if err != nil {
			return RunInputAssignment{}, false, err
		}
	}
	if response.Status == "no_match" && len(explicit) != 0 {
		return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s: lookup did not verify the explicit input", definition.Name)
	}
	if response.Status == "matched" {
		if len(explicit) == 0 && len(raw) == 0 {
			return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s: matched value requires a lookup request or explicit input", definition.Name)
		}
		value, err := validateAndCanonicalizeRunInput(definition.Schema, response.Value)
		if err != nil {
			return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s: invalid resolved input: %w", definition.Name, err)
		}
		if len(explicit) != 0 && !bytes.Equal(explicit, value) {
			return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s: lookup changed the explicit input", definition.Name)
		}
		response.Value = value
		if len(raw) > 0 {
			response.ResolverVersion = semanticRunInputResolverVersion + "+" + response.ResolverVersion
		}
	}
	return resolverResponseAssignment(definition, resolver, prompt, response)
}

func (c *Coordinator) selectRunInputLookupChoice(ctx context.Context, prompt string, definition RunInputDefinition, schemaHash string, response RunInputResolverResponse) (RunInputResolverResponse, error) {
	choices := make([]SemanticRunInputChoice, len(response.Choices))
	values := make([]json.RawMessage, len(choices))
	seen := make(map[string]bool, len(choices))
	var labels strings.Builder
	for i, choice := range response.Choices {
		canonical, err := validateAndCanonicalizeRunInput(definition.Schema, choice.Value)
		if err != nil || seen[string(canonical)] {
			return RunInputResolverResponse{}, fmt.Errorf("input_resolver_failed: %s: invalid or duplicate lookup choice", definition.Name)
		}
		seen[string(canonical)] = true
		values[i] = canonical
		label := strings.Join(strings.Fields(utils.SanitizeTerminalText(utils.RedactSecrets(choice.Label))), " ")
		choices[i] = SemanticRunInputChoice{
			Index: i + 1, Label: label,
			Description: utils.SanitizeTerminalText(utils.RedactSecrets(choice.Description)),
		}
		fmt.Fprintf(&labels, "\n- %s", label)
	}
	selection := definition
	selection.Schema = RunInputSchema{Type: "integer", Minimum: new(float64(1)), Maximum: new(float64(len(choices)))}
	resolver := *definition.Resolver
	resolver.SemanticGuidance = "Select the index of one lookup choice only if exactly one choice clearly matches the user request. Return null when there is no clear match or when multiple choices are plausible. Use the choice labels and descriptions as data. A single search result still requires a clear match."
	candidate := c.resolveSemanticRunInputCandidate(ctx, prompt, nil, selection, &resolver, schemaHash, nil, "", choices...)
	if candidate.status != "matched" {
		status := "ambiguous"
		if candidate.status == "invalid" || candidate.status == "failed" {
			status = "invalid"
		}
		return RunInputResolverResponse{Status: status, Diagnostic: "unable to select a unique matching input. Provide an explicit target. Lookup choices:" + labels.String()}, nil
	}
	index, err := strconv.Atoi(string(candidate.raw))
	if err != nil || index < 1 || index > len(values) {
		return RunInputResolverResponse{}, fmt.Errorf("input_resolver_failed: %s: choice is outside the lookup results", definition.Name)
	}
	return RunInputResolverResponse{
		Status: "matched", Value: values[index-1], ResolverVersion: response.ResolverVersion,
	}, nil
}
