package team

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
	"github.com/kjelly/hufu/internal/waitbudget"
)

// SetRunInputInvocationDir records the caller's directory before workspace selection.
func (c *Coordinator) SetRunInputInvocationDir(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runInputInvocationDir = dir
}

func (c *Coordinator) SetRunInputAssignments(assignments []RunInputAssignment) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runInputAssignments = cloneRunInputAssignments(assignments)
}

// prepareInvocationInputs admits frozen recovery evidence before any provider
// transport, while new invocations retain semantic input resolution ordering.
func (c *Coordinator) prepareInvocationInputs(ctx context.Context, prompt string) error {
	return c.prepareInvocationInputSources(ctx, prompt, localCollectionCommitOnly(ctx))
}

func (c *Coordinator) prepareInvocationInputSources(ctx context.Context, prompt string, offline bool) error {
	if err := c.ValidateHistoricalResultCycleSources(ctx); err != nil {
		return err
	}
	if c.semanticRuntime != nil && !offline {
		c.semanticRuntime.start()
	}
	if err := c.startSemanticRunInputBoundary(ctx); err != nil {
		return err
	}
	if err := c.resolveRunInputsForInvocation(ctx, prompt); err != nil {
		return err
	}
	if err := c.validateRunInputModelRoutes(c.RunInputSnapshot()); err != nil {
		return err
	}
	if err := c.checkRunInputCheckout(ctx); err != nil {
		return err
	}
	if err := c.admitResumeSources(ctx, !offline); err != nil {
		return err
	}
	if offline {
		return nil
	}
	return c.startProviderExecutionBoundary(ctx)
}

func (c *Coordinator) RunInputSnapshot() *RunInputSnapshot {
	if c == nil {
		return nil
	}
	var snapshot *RunInputSnapshot
	c.viewSessionData(func(session *SessionData) {
		for index := range session.RunInputSnapshots {
			if session.RunInputSnapshots[index].ID == session.ActiveRunInputSnapshotID {
				snapshot = CloneRunInputSnapshot(&session.RunInputSnapshots[index])
				return
			}
		}
	})
	return snapshot
}

func (c *Coordinator) resolveRunInputsForInvocation(ctx context.Context, prompt string) error {
	if c == nil || c.session == nil {
		return nil
	}
	if len(prompt) > maxRunInputPromptBytes {
		return fmt.Errorf("input_resolver_failed: invocation prompt exceeds %d bytes", maxRunInputPromptBytes)
	}
	c.mu.RLock()
	assignments := cloneRunInputAssignments(c.runInputAssignments)
	c.mu.RUnlock()
	runID := strings.TrimSpace(c.executionRunID)
	if runID == "" {
		return fmt.Errorf("run input resolution requires an active run identity")
	}
	for _, assignment := range assignments {
		if assignment.Name == requestAcceptanceInput {
			return fmt.Errorf("run input %q is runtime-owned and cannot be assigned", requestAcceptanceInput)
		}
	}
	if resume, _ := ctx.Value(sessionResumeKey{}).(bool); resume {
		frozen := c.RunInputSnapshot()
		if frozen == nil || ValidateRunInputSnapshot(frozen) != nil {
			return ResumeSourceError(c.session.Workspace, errors.New("selected resume branch has no valid frozen input snapshot"))
		}
		if err := validateResumeRunInputAssignments(c.session.RunInputDefinitions, assignments, frozen, c.session.Config.Name); err != nil {
			return ResumeSourceError(c.session.Workspace, err)
		}
		if c.requestAcceptanceEnabled() {
			if _, err := RequestAcceptanceContractFromSnapshot(frozen); err != nil {
				return ResumeSourceError(c.session.Workspace, err)
			}
		}
		return c.selectRecoveryRunInputSnapshot(frozen)
	}
	if reused, err := c.reuseEmptyRunInputContext(assignments); reused || err != nil {
		return err
	}
	if frozen, err := c.unfinishedRequestAcceptance(ctx); err != nil {
		return fmt.Errorf("recover request acceptance: %w", err)
	} else if frozen != nil {
		if err := validateResumeRunInputAssignments(c.session.RunInputDefinitions, assignments, frozen, c.session.Config.Name); err != nil {
			return err
		}
		return c.selectRecoveryRunInputSnapshot(frozen)
	}
	if frozen := c.unfinishedWorkflowRunInputSnapshot(); frozen != nil {
		if err := validateResumeRunInputAssignments(c.session.RunInputDefinitions, assignments, frozen, c.session.Config.Name); err != nil {
			return err
		}
		return c.selectRecoveryRunInputSnapshot(frozen)
	}
	if frozen, interrupted := c.interruptedRunInputSnapshot(); interrupted {
		if frozen == nil {
			return errors.New("resume_input_conflict: interrupted typed-input run has no frozen input snapshot; start with --new")
		}
		if c.requestAcceptanceEnabled() {
			if _, err := RequestAcceptanceContractFromSnapshot(frozen); err != nil {
				return fmt.Errorf("resume request acceptance: %w", err)
			}
		}
		if err := validateResumeRunInputAssignments(c.session.RunInputDefinitions, assignments, frozen, c.session.Config.Name); err != nil {
			return err
		}
		return c.selectRecoveryRunInputSnapshot(frozen)
	}
	explicit, err := resolveExplicitRunInputValues(c.session.RunInputDefinitions, assignments, c.session.Config.Name)
	if err != nil {
		return err
	}
	c.resetRunInputResolutionFailures()
	resolverAssignments, err := c.resolveRunInputCandidates(ctx, prompt, explicit, runID, true)
	if err != nil {
		return err
	}
	assignments = append(assignments, resolverAssignments...)
	if c.requestAcceptanceEnabled() {
		assignment, resolveErr := c.resolveRequestAcceptance(ctx, prompt)
		if resolveErr != nil {
			return resolveErr
		}
		assignments = append(assignments, assignment)
	}
	snapshot, err := ResolveRunInputSnapshot(c.session.RunInputDefinitions, assignments, runID, runID+":invocation", c.session.Config.Name)
	if err != nil {
		return err
	}
	if snapshot == nil {
		return nil
	}
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("encode run_inputs_resolved event: %w", err)
	}
	key := "run-inputs:" + snapshot.RunID + ":" + snapshot.InvocationID + ":" + snapshot.SnapshotHash
	if _, err := c.emitEventOnce(key, RunEvent{Type: string(EventRunInputsResolved), Actor: "runtime", Payload: payload}); err != nil {
		return fmt.Errorf("persist run_inputs_resolved event: %w", err)
	}
	return c.mutateSessionData(func(session *SessionData) error {
		session.RunInputSnapshots = appendRunInputSnapshot(session.RunInputSnapshots, *snapshot)
		session.ActiveRunInputSnapshotID = snapshot.ID
		return nil
	})
}

// Preserve the cutoff and other frozen values across a workflow phase boundary
// even when all current tasks are done and there is no interrupted Todo.
func (c *Coordinator) unfinishedWorkflowRunInputSnapshot() *RunInputSnapshot {
	if len(c.session.RunInputDefinitions) == 0 || !c.canResumeInterruptedWorkflow() {
		return nil
	}
	frozen := c.RunInputSnapshot()
	if frozen == nil {
		return nil
	}
	if slices.ContainsFunc(c.taskTracker.TodoList().Items(), func(item *TodoItem) bool {
		return item.RunInputSnapshotID == frozen.ID && item.RunInputSnapshotHash == frozen.SnapshotHash
	}) {
		return frozen
	}
	return nil
}

func (c *Coordinator) interruptedRunInputSnapshot() (*RunInputSnapshot, bool) {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil || len(c.getInterruptedTasks()) == 0 {
		return nil, false
	}
	interruptedRunID := strings.TrimSpace(c.taskTracker.TodoList().RunID())
	var snapshot *RunInputSnapshot
	c.viewSessionData(func(session *SessionData) {
		for index := range session.RunInputSnapshots {
			if session.RunInputSnapshots[index].RunID == interruptedRunID {
				snapshot = CloneRunInputSnapshot(&session.RunInputSnapshots[index])
				return
			}
		}
	})
	return snapshot, true
}

func validateResumeRunInputAssignments(definitions []RunInputDefinition, assignments []RunInputAssignment, frozen *RunInputSnapshot, teamName string) error {
	explicit, err := resolveExplicitRunInputValues(definitions, assignments, teamName)
	if err != nil {
		return err
	}
	frozenValues := make(map[string]json.RawMessage, len(frozen.Inputs))
	for _, input := range frozen.Inputs {
		frozenValues[input.Name] = input.CanonicalValue
	}
	for name, value := range explicit {
		if !bytes.Equal(value, frozenValues[name]) {
			return fmt.Errorf("resume_input_conflict: input %q differs from frozen snapshot %s; start with --new", name, frozen.ID)
		}
	}
	return nil
}

func (c *Coordinator) resolveRunInputCandidates(ctx context.Context, prompt string, explicit map[string]json.RawMessage, runID string, allowSemantic bool) ([]RunInputAssignment, error) {
	assignments := make([]RunInputAssignment, 0)
	schemaHash, err := RunInputSchemaHash(c.session.RunInputDefinitions)
	if err != nil {
		return nil, err
	}
	ctx = withRunInputResolverContext(ctx, c.session.RunInputDefinitions, explicit)
	for _, definition := range c.session.RunInputDefinitions {
		resolver := definition.Resolver
		if resolver == nil {
			continue
		}
		resolverProvider, err := c.runInputResolverProvider(resolver)
		if err != nil {
			return nil, err
		}
		if resolver.LookupSchema != nil {
			assignment, matched, err := c.resolveLookupRunInput(ctx, prompt, explicit[definition.Name], definition, resolverProvider, schemaHash, runID, allowSemantic)
			if err != nil {
				return nil, err
			}
			if matched {
				assignments = append(assignments, assignment)
			}
			continue
		}
		var semanticFailure error
		if allowSemantic && resolver.Mode == runInputResolverModeSemanticJSON && !resolver.SkipSemanticIfExplicit.presentIn(explicit) {
			assignment, matched, err := c.resolveValidatedSemanticRunInput(ctx, prompt, explicit[definition.Name], definition, resolver, resolverProvider, schemaHash, runID)
			if errors.Is(err, errSemanticRunInputFailed) {
				semanticFailure, err = err, nil
			}
			if err != nil {
				return nil, err
			}
			if matched {
				assignments = append(assignments, assignment)
				continue
			}
		}
		response, err := c.callRunInputResolver(ctx, prompt, explicit[definition.Name], nil, definition, resolver, resolverProvider, schemaHash, runID, "fallback")
		if err != nil {
			return nil, err
		}
		clarified := allowSemantic && resolver.Clarification != "" && (response.Status == "no_match" || response.Status == "ambiguous")
		if clarified {
			answer, err := c.clarifyRunInput(ctx, definition.Name, resolver.Clarification)
			if err != nil {
				return nil, err
			}
			response, err = c.callRunInputResolver(ctx, answer, nil, nil, definition, resolver, resolverProvider, schemaHash, runID, "clarification")
			if err != nil {
				return nil, err
			}
			// The clarification response is separate from the invocation prompt.
			response.Evidence = nil
			if response.Status != "matched" {
				return nil, fmt.Errorf("input_invalid: %s: %s", definition.Name, resolver.Clarification)
			}
		}
		assignment, matched, err := resolverResponseAssignment(definition, resolver, prompt, response)
		if err != nil {
			return nil, err
		}
		if matched {
			if clarified {
				assignment.Evidence = []InputEvidence{{Source: RunInputSourceResolver, Location: "clarification", Kind: "user_answer"}}
			}
			assignments = append(assignments, assignment)
			continue
		}
		if semanticFailure != nil && len(explicit[definition.Name]) == 0 {
			// The deterministic resolver only parses literal syntax, so its
			// no_match says nothing about prose. The team default then
			// replaces whatever the request asked for, as when "the last 22
			// commits" became the default 10. Failing the run would make an
			// unstable resolver model fatal, so the default applies, but
			// visibly.
			c.recordRunInputResolutionFailure(definition.Name, semanticFailure)
		}
	}
	return assignments, nil
}

func (c *Coordinator) clarifyRunInput(ctx context.Context, name, question string) (string, error) {
	args, err := json.Marshal(map[string]string{"question": question, "type": "free_text"})
	if err != nil {
		return "", err
	}
	tool := c.gatePolicyTools([]fantasy.AgentTool{tools.NewAskUserTool()})[0]
	if c.IsUnattended() {
		ctx = context.WithValue(ctx, tools.UnattendedKey, true)
	}
	response, err := tool.Run(tools.RequireExplicitAskUser(ctx), fantasy.ToolCall{ID: "clarify-run-input-" + name, Name: "ask_user", Input: string(args)})
	if err != nil {
		return "", err
	}
	var answer tools.AskUserResponse
	if response.IsError || json.Unmarshal([]byte(response.Content), &answer) != nil || answer.Cancelled || answer.Declined || strings.TrimSpace(answer.Free) == "" {
		return "", fmt.Errorf("input_missing: %s: %s", name, question)
	}
	return answer.Free, nil
}

func (p *runInputProperty) presentIn(explicit map[string]json.RawMessage) bool {
	if p == nil || len(explicit[p.Input]) == 0 {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(explicit[p.Input], &fields); err != nil {
		return false
	}
	_, present := fields[p.Property]
	return present
}

func (c *Coordinator) runInputResolverProvider(resolver *RunInputResolverSpec) (RunInputResolverProvider, error) {
	if c.session.ProviderRegistry == nil {
		return nil, errors.New("input_resolver_failed: action provider registry is unavailable")
	}
	provider, ok := c.session.ProviderRegistry.Get(resolver.Capability)
	if !ok {
		return nil, fmt.Errorf("input_resolver_failed: capability %q is not registered", resolver.Capability)
	}
	resolverProvider, ok := provider.(RunInputResolverProvider)
	if !ok {
		return nil, fmt.Errorf("input_resolver_failed: provider for %q does not implement deterministic run input resolution", resolver.Capability)
	}
	return resolverProvider, nil
}

func (c *Coordinator) callRunInputResolver(ctx context.Context, prompt string, explicit, candidate json.RawMessage, definition RunInputDefinition, resolver *RunInputResolverSpec, provider RunInputResolverProvider, schemaHash, runID, stage string) (RunInputResolverResponse, error) {
	resolverCtx := ctx
	var cancel context.CancelFunc
	if resolver.Timeout > 0 {
		resolverCtx, cancel = waitbudget.WithTimeout(ctx, time.Duration(resolver.Timeout)*time.Second)
	}
	if cancel != nil {
		defer cancel()
	}
	invocationID := "run-input-resolver:" + runID + ":" + definition.Name + ":" + schemaHash + ":" + stage
	resolverCtx = WithActionEnvironment(resolverCtx, ActionEnvironment{
		Workspace: c.session.Workspace, Repository: c.projectDir, TeamName: c.session.Config.Name,
		RunID: runID, TaskID: "<run-input:" + definition.Name + ">", Attempt: 1, ActionInvocationID: invocationID,
	})
	contextInputs, err := runInputResolverContextInputs(ctx, resolver.ContextInputs)
	if err != nil {
		return RunInputResolverResponse{}, fmt.Errorf("input_resolver_failed: %s: %w", definition.Name, err)
	}
	request := RunInputResolverRequest{
		Type: "resolve_run_input", InputName: definition.Name, Prompt: prompt,
		ExplicitValue: slices.Clone(explicit), CandidateValue: slices.Clone(candidate), SchemaHash: schemaHash, ResolverID: resolver.ID,
		ContextInputs: contextInputs,
	}
	if resolver.LookupSchema != nil {
		c.mu.RLock()
		request.InvocationDir = c.runInputInvocationDir
		c.mu.RUnlock()
		request.Preview = stage == "lookup-preview"
		request.NoNet = c.noNet
	}
	response, err := provider.ResolveRunInput(resolverCtx, request)
	if err != nil {
		return RunInputResolverResponse{}, fmt.Errorf("input_resolver_failed: %s: %w", definition.Name, err)
	}
	if err := validateRunInputResolverResponse(response); err != nil {
		return RunInputResolverResponse{}, fmt.Errorf("input_resolver_failed: %s: %w", definition.Name, err)
	}
	if response.Status == "choices" && resolver.LookupSchema == nil {
		return RunInputResolverResponse{}, fmt.Errorf("input_resolver_failed: %s: choices require a lookup schema", definition.Name)
	}
	return response, nil
}

func resolverResponseAssignment(definition RunInputDefinition, resolver *RunInputResolverSpec, prompt string, response RunInputResolverResponse) (RunInputAssignment, bool, error) {
	switch response.Status {
	case "no_match":
		return RunInputAssignment{}, false, nil
	case "ambiguous":
		return RunInputAssignment{}, false, fmt.Errorf("input_ambiguous: %s: %s", definition.Name, utils.RedactSecrets(response.Diagnostic))
	case "invalid":
		return RunInputAssignment{}, false, fmt.Errorf("input_invalid: %s: %s", definition.Name, utils.RedactSecrets(response.Diagnostic))
	case "matched":
		evidence := make([]InputEvidence, len(response.Evidence))
		for index, item := range response.Evidence {
			if item.End > len(prompt) {
				return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s evidence range exceeds invocation prompt", definition.Name)
			}
			evidence[index] = InputEvidence{Source: RunInputSourceResolver, Location: "invocation_prompt", Start: item.Start, End: item.End, Kind: item.Kind}
		}
		return RunInputAssignment{
			Name: definition.Name, RawValue: slices.Clone(response.Value), Source: RunInputSourceResolver,
			ResolverID: resolver.ID, ResolverVersion: response.ResolverVersion, Evidence: evidence,
		}, true, nil
	default:
		return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s returned unsupported status %q", definition.Name, response.Status)
	}
}

type semanticRunInputCandidate struct {
	assignment RunInputAssignment
	raw        json.RawMessage
	status     string
	diagnostic string
}

func (c *Coordinator) resolveValidatedSemanticRunInput(ctx context.Context, prompt string, explicit json.RawMessage, definition RunInputDefinition, resolver *RunInputResolverSpec, provider RunInputResolverProvider, schemaHash, runID string) (RunInputAssignment, bool, error) {
	candidate := c.resolveSemanticRunInputCandidate(ctx, prompt, explicit, definition, resolver, schemaHash, nil, "")
	if candidate.status == "no_match" {
		return RunInputAssignment{}, false, nil
	}
	repaired := false
	validationAttempt := 0
	for {
		if candidate.status == "failed" {
			return RunInputAssignment{}, false, fmt.Errorf("%w: %s", errSemanticRunInputFailed, utils.TruncateRunes(utils.RedactSecrets(candidate.diagnostic), maxSemanticRepairDiagnosticRunes))
		}
		if candidate.status == "invalid" {
			if repaired {
				return RunInputAssignment{}, false, fmt.Errorf("input_invalid: %s: semantic candidate remained invalid after one repair: %s", definition.Name, utils.RedactSecrets(candidate.diagnostic))
			}
			repaired = true
			candidate = c.resolveSemanticRunInputCandidate(ctx, prompt, explicit, definition, resolver, schemaHash, candidate.raw, candidate.diagnostic)
			if candidate.status == "no_match" {
				return RunInputAssignment{}, false, fmt.Errorf("input_invalid: %s: semantic repair returned no value", definition.Name)
			}
			continue
		}

		validationAttempt++
		response, err := c.callRunInputResolver(ctx, prompt, explicit, candidate.assignment.RawValue, definition, resolver, provider, schemaHash, runID, fmt.Sprintf("candidate-%d", validationAttempt))
		if err != nil {
			return RunInputAssignment{}, false, err
		}
		switch response.Status {
		case "matched":
			if len(response.Evidence) != 0 {
				return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s candidate validator returned prompt evidence", definition.Name)
			}
			validated, err := validateAndCanonicalizeRunInput(definition.Schema, response.Value)
			if err != nil {
				return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s validator returned an invalid typed value: %w", definition.Name, err)
			}
			if !bytes.Equal(validated, candidate.assignment.RawValue) {
				return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s validator changed the semantic candidate instead of validating it", definition.Name)
			}
			candidate.assignment.ResolverVersion = semanticRunInputResolverVersion + "+" + response.ResolverVersion
			return candidate.assignment, true, nil
		case "invalid":
			candidate.status = "invalid"
			candidate.diagnostic = response.Diagnostic
		case "ambiguous":
			return RunInputAssignment{}, false, fmt.Errorf("input_ambiguous: %s: %s", definition.Name, utils.RedactSecrets(response.Diagnostic))
		case "no_match":
			return RunInputAssignment{}, false, fmt.Errorf("input_resolver_failed: %s candidate validator returned no_match", definition.Name)
		}
	}
}

func (c *Coordinator) resolveSemanticRunInputCandidate(ctx context.Context, prompt string, explicit json.RawMessage, definition RunInputDefinition, resolver *RunInputResolverSpec, schemaHash string, previous json.RawMessage, diagnostic string, choices ...SemanticRunInputChoice) semanticRunInputCandidate {
	semanticResolver := c.semanticRunInputResolver()
	if semanticResolver == nil {
		return semanticRunInputCandidate{status: "no_match"}
	}
	request := SemanticRunInputRequest{
		InputName: definition.Name, Prompt: prompt, Schema: definition.Schema, SchemaHash: schemaHash,
		ResolverID: resolver.ID, ExplicitValue: slices.Clone(explicit), Guidance: resolver.SemanticGuidance,
		PreviousValue: slices.Clone(previous), Diagnostic: diagnostic, LookupChoices: choices,
		UseCoordinatorModel: resolver.UseCoordinatorModel,
	}
	request.Attempt = 1
	raw, err := resolveSemanticRunInputOnce(ctx, semanticResolver, resolver, request)
	for request.Attempt < semanticRunInputAttempts && err != nil && !errors.Is(err, errSemanticRunInputUnavailable) && ctx.Err() == nil {
		// A dropped stream, a timeout, or a truncated answer is usually
		// transient; each retry allows more time and output.
		request.Attempt++
		raw, err = resolveSemanticRunInputOnce(ctx, semanticResolver, resolver, request)
	}
	if errors.Is(err, errSemanticRunInputUnavailable) {
		// No semantic resolver is configured; only the deterministic resolver
		// and the default apply, which is the team's declared behavior.
		return semanticRunInputCandidate{status: "no_match"}
	}
	if err != nil {
		return semanticRunInputCandidate{raw: slices.Clone(raw), status: "failed", diagnostic: err.Error()}
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return semanticRunInputCandidate{raw: slices.Clone(raw), status: "no_match"}
	}
	// Required properties the schema pins to one value are supplied here, not
	// left to the model, which the guidance tells to omit what is unstated.
	raw = fillSingleValueRequiredProperties(definition.Schema, raw)
	canonical, err := validateAndCanonicalizeRunInput(definition.Schema, raw)
	if err != nil {
		return semanticRunInputCandidate{raw: slices.Clone(raw), status: "invalid", diagnostic: err.Error()}
	}
	if semanticJSONContainsCommand(canonical) {
		return semanticRunInputCandidate{raw: slices.Clone(canonical), status: "invalid", diagnostic: "semantic candidate contains a command-shaped value"}
	}
	return semanticRunInputCandidate{
		raw: slices.Clone(canonical), status: "matched",
		assignment: RunInputAssignment{
			Name: definition.Name, RawValue: canonical, Source: RunInputSourceResolver,
			ResolverID: resolver.ID, ResolverVersion: semanticRunInputResolverVersion,
			Evidence: []InputEvidence{{Source: RunInputSourceResolver, Location: "invocation_prompt", Kind: "semantic_json"}},
		},
	}
}

// resolveSemanticRunInputOnce runs one translation attempt. The timeout grows
// with the attempt number, so a slow route gets 1x, 2x, then 3x the declared
// timeout.
func resolveSemanticRunInputOnce(ctx context.Context, semanticResolver SemanticRunInputResolver, resolver *RunInputResolverSpec, request SemanticRunInputRequest) (json.RawMessage, error) {
	resolverCtx := ctx
	if resolver.Timeout > 0 {
		var cancel context.CancelFunc
		resolverCtx, cancel = waitbudget.WithTimeout(ctx, time.Duration(resolver.Timeout*max(request.Attempt, 1))*time.Second)
		defer cancel()
	}
	return semanticResolver.Resolve(resolverCtx, request)
}

func (c *Coordinator) previewRunInputs(ctx context.Context, prompt string) (*RunInputSnapshot, error) {
	if c == nil || c.session == nil {
		return nil, nil
	}
	c.mu.RLock()
	assignments := cloneRunInputAssignments(c.runInputAssignments)
	c.mu.RUnlock()
	explicit, err := resolveExplicitRunInputValues(c.session.RunInputDefinitions, assignments, c.session.Config.Name)
	if err != nil {
		return nil, err
	}
	resolverAssignments, err := c.resolveRunInputCandidates(ctx, prompt, explicit, "dry-run", false)
	if err != nil {
		return nil, err
	}
	assignments = append(assignments, resolverAssignments...)
	definitions := slices.DeleteFunc(cloneRunInputDefinitions(c.session.RunInputDefinitions), func(definition RunInputDefinition) bool {
		return definition.Name == requestAcceptanceInput
	})
	if len(definitions) == 0 && len(assignments) == 0 {
		return nil, nil // Preview does not create invocation identity.
	}
	return ResolveRunInputSnapshot(definitions, assignments, "dry-run", "dry-run:invocation", c.session.Config.Name)
}

func cloneRunInputAssignments(src []RunInputAssignment) []RunInputAssignment {
	clone := slices.Clone(src)
	for index := range clone {
		clone[index].RawValue = slices.Clone(src[index].RawValue)
		clone[index].Evidence = slices.Clone(src[index].Evidence)
	}
	return clone
}
