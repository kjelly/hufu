package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/execution"
)

// ExecutionInputModelRouteSnapshot records the direct language-model targets
// an operator selected through one model-route run input. Every model also has
// an entry in ExecutionPolicySnapshot.ModelRoutes. A resumed run restores these
// selections from the frozen policy, so later inputs cannot change them.
type ExecutionInputModelRouteSnapshot struct {
	Input  string   `json:"input"`
	Models []string `json:"models"`
}

// WithRunInputModelAssignments supplies the operator's explicit run-input
// values before the execution policy is frozen. Only the team's model-route
// inputs are read here; every input is validated again when the run resolves
// its typed inputs.
func WithRunInputModelAssignments(assignments []RunInputAssignment) CoordinatorOption {
	return func(params *coordinatorParams) error {
		params.RunInputModelAssignments = cloneRunInputAssignments(assignments)
		return nil
	}
}

// validateModelRouteInputDefinition keeps a model-route input under explicit
// operator control: no resolver can derive it from prose and no default can
// widen the policy of a run that did not ask for it.
func validateModelRouteInputDefinition(definition RunInputDefinition) error {
	if !definition.ModelRoutes {
		return nil
	}
	switch {
	case definition.Schema.Type == "string":
	case definition.Schema.Type == "array" && definition.Schema.Items != nil && definition.Schema.Items.Type == "string":
	default:
		return errors.New("requires a string or an array of strings")
	}
	if definition.Resolver != nil {
		return errors.New("accepts only explicit operator values; remove the resolver")
	}
	if len(definition.Default) > 0 {
		models, err := decodeModelRouteInputValue(definition.Default)
		if err != nil {
			return err
		}
		if len(models) > 0 {
			return errors.New("cannot declare a non-empty default")
		}
	}
	return nil
}

// runInputModelSelections reads the explicit CLI and file values of the
// model-route inputs, validates every selector, and returns their canonical
// backend-qualified targets in the order the operator gave them.
func runInputModelSelections(definitions []RunInputDefinition, assignments []RunInputAssignment, teamName string) ([]ExecutionInputModelRouteSnapshot, error) {
	routeDefinitions := make([]RunInputDefinition, 0)
	for _, definition := range definitions {
		if definition.ModelRoutes {
			routeDefinitions = append(routeDefinitions, definition)
		}
	}
	if len(routeDefinitions) == 0 {
		return nil, nil
	}
	explicit := slices.DeleteFunc(cloneRunInputAssignments(assignments), func(assignment RunInputAssignment) bool {
		return !slices.ContainsFunc(routeDefinitions, func(definition RunInputDefinition) bool { return definition.Name == assignment.Name })
	})
	values, err := resolveExplicitRunInputValues(routeDefinitions, explicit, teamName)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(routeDefinitions, func(left, right RunInputDefinition) int { return strings.Compare(left.Name, right.Name) })
	selections := make([]ExecutionInputModelRouteSnapshot, 0, len(routeDefinitions))
	for _, definition := range routeDefinitions {
		value, ok := values[definition.Name]
		if !ok {
			continue
		}
		models, err := canonicalModelRouteInputModels(definition.Name, value)
		if err != nil {
			return nil, err
		}
		if len(models) > 0 {
			selections = append(selections, ExecutionInputModelRouteSnapshot{Input: definition.Name, Models: models})
		}
	}
	return selections, nil
}

func canonicalModelRouteInputModels(input string, value json.RawMessage) ([]string, error) {
	raw, err := decodeModelRouteInputValue(value)
	if err != nil {
		return nil, fmt.Errorf("input_invalid: %s: %w", input, err)
	}
	models := make([]string, 0, len(raw))
	for _, model := range raw {
		canonical, err := canonicalModelRouteTarget(model)
		if err != nil {
			return nil, fmt.Errorf("input_invalid: %s: model %q: %w", input, model, err)
		}
		if slices.Contains(models, canonical) {
			return nil, fmt.Errorf("input_invalid: %s: model %q duplicates %q after normalization", input, model, canonical)
		}
		models = append(models, canonical)
	}
	return models, nil
}

func decodeModelRouteInputValue(value json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var model string
		if err := json.Unmarshal(trimmed, &model); err != nil {
			return nil, fmt.Errorf("decode model selector: %w", err)
		}
		if model == "" {
			return nil, nil
		}
		return []string{model}, nil
	}
	var models []string
	if err := json.Unmarshal(trimmed, &models); err != nil {
		return nil, fmt.Errorf("decode model selectors: %w", err)
	}
	return models, nil
}

func canonicalModelRouteTarget(model string) (string, error) {
	selector, err := execution.ParseExecutionSelector(model)
	if err != nil {
		return "", err
	}
	if selector.Backend == "" {
		return "", errors.New("requires a backend-qualified model selector such as ollama/<model>")
	}
	return execution.ExecutionTarget{Backend: selector.Backend, Model: selector.Model}.String(), nil
}

func cloneExecutionInputModelRoutes(src []ExecutionInputModelRouteSnapshot) []ExecutionInputModelRouteSnapshot {
	if src == nil {
		return nil
	}
	clone := make([]ExecutionInputModelRouteSnapshot, len(src))
	for index := range src {
		clone[index] = ExecutionInputModelRouteSnapshot{Input: src[index].Input, Models: slices.Clone(src[index].Models)}
	}
	return clone
}

// freezeInputModelRoutes admits each selected model through the same route,
// backend, provider and protocol checks as configured models. A selection
// must resolve to a configured direct language-model backend.
func (c *Coordinator) freezeInputModelRoutes(state *executionPolicyState, version int, relevantCostTargets map[string]struct{}) error {
	for _, selection := range c.inputModelRoutes {
		for _, model := range selection.Models {
			kind, err := c.freezeExecutionModelRoute(state, executionPolicyModelInput{model: model}, version, relevantCostTargets)
			if err != nil {
				return fmt.Errorf("input_invalid: %s: model %q: %w", selection.Input, model, err)
			}
			if kind != execution.BackendKindLLM {
				return fmt.Errorf("input_invalid: %s: model %q must use a configured direct language-model backend, not a %s backend", selection.Input, model, kind)
			}
		}
	}
	if len(c.inputModelRoutes) > 0 {
		state.snapshot.InputModelRoutes = cloneExecutionInputModelRoutes(c.inputModelRoutes)
	}
	return nil
}

func validateExecutionInputModelRoutes(snapshot *ExecutionPolicySnapshot) error {
	seen := make(map[string]struct{}, len(snapshot.InputModelRoutes))
	for _, selection := range snapshot.InputModelRoutes {
		if !runInputNamePattern.MatchString(selection.Input) || len(selection.Models) == 0 {
			return fmt.Errorf("execution policy snapshot input model route is incomplete")
		}
		if _, duplicate := seen[selection.Input]; duplicate {
			return fmt.Errorf("execution policy snapshot repeats input model route %q", selection.Input)
		}
		seen[selection.Input] = struct{}{}
		for _, model := range selection.Models {
			if !policyAdmitsDirectModel(snapshot, model) {
				return fmt.Errorf("execution policy snapshot input %q selects model %q without a direct language-model route", selection.Input, model)
			}
		}
	}
	return nil
}

// policyAdmitsDirectModel reports whether a canonical backend-qualified target
// has a frozen route to a direct language-model backend.
func policyAdmitsDirectModel(snapshot *ExecutionPolicySnapshot, model string) bool {
	selector, err := execution.ParseExecutionSelector(model)
	if snapshot == nil || err != nil || selector.Backend == "" {
		return false
	}
	return slices.ContainsFunc(snapshot.Backends, func(backend ExecutionBackendPolicySnapshot) bool {
		return backend.Backend == selector.Backend && backend.Kind == string(execution.BackendKindLLM)
	}) && slices.ContainsFunc(snapshot.ModelRoutes, func(route ExecutionModelRouteSnapshot) bool {
		routeSelector, parseErr := execution.ParseExecutionSelector(route.Model)
		return parseErr == nil && route.Backend == selector.Backend && routeSelector.Model == selector.Model
	})
}

// adoptFrozenInputModelRoutes restores the operator's original selections
// when a later invocation of the session supplies none. Explicit selections
// are never replaced: if they differ from the frozen policy, admission reports
// the drift instead.
func (c *Coordinator) adoptFrozenInputModelRoutes(frozen *ExecutionPolicySnapshot) error {
	if c == nil || frozen == nil || len(frozen.InputModelRoutes) == 0 || len(c.inputModelRoutes) > 0 {
		return nil
	}
	c.inputModelRoutes = cloneExecutionInputModelRoutes(frozen.InputModelRoutes)
	state, err := newExecutionPolicyState(c)
	if err != nil {
		c.inputModelRoutes = nil
		return fmt.Errorf("restore frozen run input model routes: %w", err)
	}
	if c.costManager != nil && !costPolicySnapshotsEqual(c.executionPolicy.snapshot, state.snapshot) {
		manager := newCostManager(state.snapshot.Cost)
		if err := c.rehydrateCostManager(manager); err != nil {
			c.inputModelRoutes = nil
			return err
		}
		c.costManager = manager
	}
	c.executionPolicy = state
	return nil
}

func costPolicySnapshotsEqual(left, right *ExecutionPolicySnapshot) bool {
	leftJSON, leftErr := json.Marshal(left.Cost)
	rightJSON, rightErr := json.Marshal(right.Cost)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

func (c *Coordinator) rehydrateCostManager(manager *CostManager) error {
	if c.eventStore == nil {
		return nil
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		return fmt.Errorf("read cost ledger for frozen run input model routes: %w", err)
	}
	tree, err := LoadSessionTree(c.canonicalJournalOwner().session.Workspace)
	if err != nil {
		return fmt.Errorf("load cost ledger session tree: %w", err)
	}
	if err := manager.Rehydrate(FilterEventsForBranch(events, tree, c.activeBranchID())); err != nil {
		return fmt.Errorf("replay cost ledger for frozen run input model routes: %w", err)
	}
	return nil
}

// validateRunInputModelRoutes requires a non-empty model-route input value to
// name exactly the selection frozen for that input. A model admitted for
// another reason, such as the worker model, does not satisfy it, so the typed
// value the tasks read always agrees with input_model_routes. An empty value
// selects no models. It runs after typed inputs are resolved and before any
// task, so evidence is never collected for a run that would fail at dispatch.
func (c *Coordinator) validateRunInputModelRoutes(snapshot *RunInputSnapshot) error {
	if c == nil || c.session == nil || c.executionPolicy == nil || snapshot == nil {
		return nil
	}
	for _, definition := range c.session.RunInputDefinitions {
		if !definition.ModelRoutes {
			continue
		}
		var frozen []string
		for _, selection := range c.executionPolicy.snapshot.InputModelRoutes {
			if selection.Input == definition.Name {
				frozen = selection.Models
			}
		}
		for _, input := range snapshot.Inputs {
			if input.Name != definition.Name {
				continue
			}
			models, err := canonicalModelRouteInputModels(definition.Name, input.CanonicalValue)
			if err != nil {
				return err
			}
			if len(models) == 0 {
				continue
			}
			for _, model := range models {
				if !slices.Contains(frozen, model) || !policyAdmitsDirectModel(c.executionPolicy.snapshot, model) {
					return fmt.Errorf("input_invalid: %s: model %q is not admitted by the frozen run execution policy; pass it with --input when the run starts", definition.Name, model)
				}
			}
			if !slices.Equal(models, frozen) {
				return fmt.Errorf("input_invalid: %s: value %q does not match the selection %q frozen for this run; repeat the original value in the same order", definition.Name, models, frozen)
			}
		}
	}
	return nil
}
