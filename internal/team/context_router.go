package team

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	contextstore "github.com/kjelly/hufu/internal/context"
)

type ContextDecisionReason string

const (
	ContextIncludedRequired       ContextDecisionReason = "required"
	ContextIncludedRelevant       ContextDecisionReason = "relevant"
	ContextOmittedLifecycle       ContextDecisionReason = "lifecycle_ineligible"
	ContextOmittedExpired         ContextDecisionReason = "expired"
	ContextOmittedPhase           ContextDecisionReason = "phase_mismatch"
	ContextOmittedTrigger         ContextDecisionReason = "trigger_mismatch"
	ContextOmittedRole            ContextDecisionReason = "role_mismatch"
	ContextOmittedCapability      ContextDecisionReason = "capability_mismatch"
	ContextOmittedTool            ContextDecisionReason = "tool_mismatch"
	ContextOmittedErrorClass      ContextDecisionReason = "error_class_mismatch"
	ContextOmittedEnvironment     ContextDecisionReason = "environment_mismatch"
	ContextOmittedBelowThreshold  ContextDecisionReason = "below_relevance"
	ContextOmittedInjectLimit     ContextDecisionReason = "inject_limit"
	ContextOmittedBudget          ContextDecisionReason = "token_budget"
	ContextOmittedDuplicate       ContextDecisionReason = "duplicate"
	ContextOmittedNotApplicable   ContextDecisionReason = "not_applicable"
	ContextOmittedEmptyContent    ContextDecisionReason = "empty_content"
	ContextOmittedWorkerSTMOnly   ContextDecisionReason = "worker_stm_only"
	ContextOmittedNotMaterialized ContextDecisionReason = "not_materialized"
)

type ContextRouteDecision struct {
	ContextItemID     string                `json:"context_item_id"`
	Kind              string                `json:"kind,omitempty"`
	Source            string                `json:"source,omitempty"`
	ContentHash       string                `json:"content_hash,omitempty"`
	InvariantSeverity InvariantSeverity     `json:"invariant_severity,omitempty"`
	Included          bool                  `json:"included"`
	Reason            ContextDecisionReason `json:"reason"`
	BaseScore         float64               `json:"base_score,omitempty"`
	FinalScore        float64               `json:"final_score,omitempty"`
}

type ContextRoute struct {
	Request   ContextRequest
	Bundle    CanonicalContextBundle
	Decisions []ContextRouteDecision
}

type ContextRouter interface {
	Route(context.Context, ContextRequest) (ContextRoute, error)
}

type ContextActivation struct {
	Phases       []string
	Triggers     []string
	Roles        []string
	Capabilities []string
	Tools        []string
	ErrorClasses []string
	Environment  []string
}

func parseActivationValues(value string) []string {
	return normalizedRequestTokens(strings.Split(value, ","))
}

func ParseContextActivation(metadata map[string]string) (ContextActivation, error) {
	activation := ContextActivation{}
	if metadata == nil {
		return activation, nil
	}
	allowedKeys := map[string]bool{
		"activation.phases": true, "activation.triggers": true, "activation.roles": true,
		"activation.capabilities": true, "activation.tools": true,
		"activation.error_classes": true, "activation.environment": true,
	}
	for key := range metadata {
		if strings.HasPrefix(key, "activation.") && !allowedKeys[key] {
			return ContextActivation{}, fmt.Errorf("unsupported context activation key %q", key)
		}
	}
	fields := []struct {
		key string
		out *[]string
	}{{"activation.phases", &activation.Phases}, {"activation.triggers", &activation.Triggers}, {"activation.roles", &activation.Roles}, {"activation.capabilities", &activation.Capabilities}, {"activation.tools", &activation.Tools}, {"activation.error_classes", &activation.ErrorClasses}, {"activation.environment", &activation.Environment}}
	for _, field := range fields {
		if raw, ok := metadata[field.key]; ok {
			*field.out = parseActivationValues(raw)
			if len(*field.out) == 0 {
				return ContextActivation{}, fmt.Errorf("%s must contain at least one token", field.key)
			}
		}
	}
	for _, phase := range activation.Phases {
		if !validContextRequestPhase(Phase(strings.ToUpper(phase))) {
			return ContextActivation{}, fmt.Errorf("invalid activation phase %q", phase)
		}
	}
	for _, trigger := range activation.Triggers {
		if !validContextTrigger(ContextTrigger(trigger)) {
			return ContextActivation{}, fmt.Errorf("invalid activation trigger %q", trigger)
		}
	}
	return activation, nil
}

func tokenMatches(allowed []string, actual ...string) bool {
	if len(allowed) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(actual))
	for _, value := range actual {
		set[strings.ToLower(strings.TrimSpace(value))] = struct{}{}
	}
	for _, value := range allowed {
		if _, ok := set[value]; ok {
			return true
		}
	}
	return false
}

func MatchContextActivation(activation ContextActivation, request ContextRequest) (bool, ContextDecisionReason) {
	if !tokenMatches(activation.Phases, string(request.Phase)) {
		return false, ContextOmittedPhase
	}
	if !tokenMatches(activation.Triggers, string(request.Trigger)) {
		return false, ContextOmittedTrigger
	}
	if !tokenMatches(activation.Roles, request.AgentRole) {
		return false, ContextOmittedRole
	}
	if !tokenMatches(activation.Capabilities, request.Capabilities...) {
		return false, ContextOmittedCapability
	}
	toolName, errorClass := "", ""
	if request.Failure != nil {
		toolName = request.Failure.ToolName
		errorClass = request.Failure.ErrorClass
		if errorClass == "" {
			errorClass = string(request.Failure.Class)
		}
	}
	if !tokenMatches(activation.Tools, toolName) {
		return false, ContextOmittedTool
	}
	if !tokenMatches(activation.ErrorClasses, errorClass) {
		return false, ContextOmittedErrorClass
	}
	if !tokenMatches(activation.Environment, request.EnvironmentFingerprint) {
		return false, ContextOmittedEnvironment
	}
	return true, ContextIncludedRelevant
}

// evaluateLifecycleEligibility is the request-independent part of
// EvaluateContextEligibility: lifecycle, supersession, validity, and stale
// environment. It returns "" when the item passes.
func evaluateLifecycleEligibility(item contextstore.ContextItem, runID string, now time.Time) ContextDecisionReason {
	if item.Lifecycle == contextstore.LifecycleCandidate {
		if runID == "" || item.Metadata["run_id"] != runID {
			return ContextOmittedLifecycle
		}
	} else if item.Lifecycle != "" && item.Lifecycle != contextstore.LifecycleConfirmed {
		return ContextOmittedLifecycle
	}
	if item.SupersededBy != "" {
		return ContextOmittedLifecycle
	}
	if (item.ValidFrom != nil && now.Before(*item.ValidFrom)) || (item.ValidUntil != nil && !now.Before(*item.ValidUntil)) || (item.ExpiresAt != nil && !now.Before(*item.ExpiresAt)) {
		return ContextOmittedExpired
	}
	if staleEnvironmentPenalty(item) > 0 {
		return ContextOmittedEnvironment
	}
	return ""
}

func EvaluateContextEligibility(item contextstore.ContextItem, request ContextRequest, runID string, now time.Time) (bool, ContextDecisionReason, error) {
	if reason := evaluateLifecycleEligibility(item, runID, now); reason != "" {
		return false, reason, nil
	}
	activation, err := ParseContextActivation(item.Metadata)
	if err != nil {
		return false, "", err
	}
	// Verification is deliberately isolated from generic historical chatter.
	// Legacy metadata-free memory remains compatible with dispatch/retry in
	// other phases, but a verifier only receives memory explicitly activated
	// for VERIFY.
	if request.Phase == PhaseVerify && (len(activation.Phases) == 0 || !tokenMatches(activation.Phases, string(PhaseVerify))) {
		return false, ContextOmittedPhase, nil
	}
	eligible, reason := MatchContextActivation(activation, request)
	if !eligible {
		return false, reason, nil
	}
	if item.MustKeep {
		return true, ContextIncludedRequired, nil
	}
	return true, ContextIncludedRelevant, nil
}

type coordinatorContextRouter struct{ coordinator *Coordinator }

func (c *Coordinator) contextRouter() ContextRouter { return coordinatorContextRouter{coordinator: c} }

type typedActivationReader interface {
	ActivationForItem(context.Context, string) (contextstore.ActivationRecord, error)
}

func activationItemFromRepository(ctx context.Context, repo contextstore.Repository, item contextstore.ContextItem) (contextstore.ContextItem, error) {
	reader, ok := repo.(typedActivationReader)
	if !ok {
		return item, nil
	}
	record, err := reader.ActivationForItem(ctx, item.ID)
	if err != nil {
		return item, err
	}
	return itemWithContextActivation(item, record), nil
}

func itemWithContextActivation(item contextstore.ContextItem, record contextstore.ActivationRecord) contextstore.ContextItem {
	metadata := make(map[string]string, len(item.Metadata)+7)
	for key, value := range item.Metadata {
		metadata[key] = value
	}
	for key, value := range map[string]string{"activation.phases": record.Phases, "activation.triggers": record.Triggers, "activation.roles": record.Roles, "activation.capabilities": record.Capabilities, "activation.tools": record.Tools, "activation.error_classes": record.ErrorClasses, "activation.environment": record.Environment} {
		if strings.TrimSpace(value) == "" {
			delete(metadata, key)
		} else {
			metadata[key] = value
		}
	}
	item.Metadata = metadata
	return item
}

// isSharedRuleRevision reports whether item mirrors a rule revision that an
// invocation snapshot pins. Such rows reach a model only through
// applyPinnedRuleSnapshot: the repository lists the latest effective revision,
// so any other live read would expose an unconfirmed or rejected one.
// Agent-, branch- and task-scoped revisions are not part of the snapshot.
func isSharedRuleRevision(item contextstore.ContextItem) bool {
	s := item.Scope
	return item.Source.Type == contextstore.SourceTypeRuleRevision &&
		s.AgentID == "" && s.BranchID == "" && s.TaskID == "" && s.AttemptID == ""
}

// mustSurviveSelection reports whether a routed shared row is kept whatever
// optional ranking chooses; every step that rebuilds the selection applies it.
// A shared rule row here can only be a pinned one, which live search no longer
// returns once it has been superseded.
func mustSurviveSelection(item contextstore.ContextItem) bool {
	return item.MustKeep || isSharedRuleRevision(item)
}

// applyPinnedRuleSnapshot replaces rule revisions in both shared projections
// with the active snapshot's pinned set. Rule revisions can be mirrored into
// either projection by scope, so filtering only one would expose an
// unconfirmed revision next to the approved one.
func (c *Coordinator) applyPinnedRuleSnapshot(ctx context.Context, scope contextstore.Scope, session, persistent []contextstore.ContextItem) ([]contextstore.ContextItem, []contextstore.ContextItem, error) {
	snap, err := c.EnsureInvocationRuleSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	if snap == nil {
		return session, persistent, nil
	}
	reader, hasReader := c.contextRepo.(ruleRevisionScopedReader)
	if !hasReader {
		return nil, nil, fmt.Errorf("%w: context repository cannot hydrate pinned rule revisions", ErrRuleRevisionScopeViolation)
	}
	filter := func(items []contextstore.ContextItem) []contextstore.ContextItem {
		out := make([]contextstore.ContextItem, 0, len(items)+len(snap.Bindings))
		for _, item := range items {
			if item.Source.Type == contextstore.SourceTypeRuleRevision {
				continue
			}
			out = append(out, item)
		}
		return out
	}
	session = filter(session)
	persistent = filter(persistent)
	for _, b := range snap.Bindings {
		rev, readErr := reader.GetRuleRevisionScoped(ctx, b.RevisionID, contextstore.ScopedReadOptions{Scope: scope, IncludeContent: true})
		if readErr != nil {
			return nil, nil, fmt.Errorf("%w: hydrate %s: %v", ErrRuleRevisionScopeViolation, b.RevisionID, readErr)
		}
		if rev.RuleKey != b.RuleKey || rev.Ordinal != b.Ordinal || rev.ContentHash != b.ContentHash {
			return nil, nil, fmt.Errorf("%w: pinned binding mismatch for %s", ErrRuleRevisionScopeViolation, b.RevisionID)
		}
		persistent = append(persistent, contextstore.RuleRevisionContextItem(rev))
	}
	return session, persistent, nil
}

// authorizedPinnedRules returns the pinned rules request is eligible to read.
func (c *Coordinator) authorizedPinnedRules(ctx context.Context, request ContextRequest) ([]contextstore.ContextItem, error) {
	if c.contextRepo == nil {
		return nil, nil
	}
	_, pinned, err := c.applyPinnedRuleSnapshot(ctx, c.contextScope(), nil, nil)
	if err != nil {
		return nil, err
	}
	eligible := pinned[:0]
	for _, item := range pinned {
		item, err = activationItemFromRepository(ctx, c.contextRepo, item)
		if err != nil {
			return nil, fmt.Errorf("context item %s activation projection: %w", item.ID, err)
		}
		ok, _, err := EvaluateContextEligibility(item, request, c.candidateRunID(request), contextstore.EvaluationTime(ctx))
		if err != nil {
			return nil, fmt.Errorf("context item %s activation: %w", item.ID, err)
		}
		if ok {
			eligible = append(eligible, item)
		}
	}
	return eligible, nil
}

func (router coordinatorContextRouter) Route(ctx context.Context, request ContextRequest) (ContextRoute, error) {
	if err := request.Validate(); err != nil {
		return ContextRoute{}, err
	}
	ctx = withContextQueryIdentity(ctx, request)
	if finish := startContextStage(ctx, request.RequestID, request.ModelExecutionID, "routing"); finish != nil {
		defer finish()
	}
	c := router.coordinator
	if c == nil || c.session == nil {
		return ContextRoute{Request: request}, nil
	}
	ctx = c.withContextQueryPolicy(ctx)
	now := contextstore.EvaluationTime(ctx)
	ctx = contextstore.WithEvaluationTime(ctx, now)
	route := ContextRoute{Request: request, Bundle: CanonicalContextBundle{EvaluatedAt: now}}
	mode := c.invariantVerificationModeForRequest(request)
	if !validInvariantVerificationMode(mode) {
		return ContextRoute{}, fmt.Errorf("task %q has invalid invariant verification mode %q", request.TaskID, mode)
	}
	if mode != "" {
		touchedPaths, err := normalizeRequestTouchedPaths(request.TouchedPaths)
		if err != nil {
			return ContextRoute{}, fmt.Errorf("task %q invariant routing: %w", request.TaskID, err)
		}
		catalog := cloneInvariantCatalog(c.session.InvariantCatalog)
		slices.SortFunc(catalog, func(left, right InvariantDefinition) int { return strings.Compare(left.ID, right.ID) })
		for _, definition := range catalog {
			item, materializeErr := materializeInvariantContextItem(c, definition)
			if materializeErr != nil {
				return ContextRoute{}, materializeErr
			}
			applicable := invariantAppliesToTouchedPaths(definition, touchedPaths)
			reason := ContextOmittedNotApplicable
			if applicable {
				reason = ContextIncludedRequired
				route.Bundle.RepositoryInvariants = append(route.Bundle.RepositoryInvariants, item)
			}
			route.Decisions = append(route.Decisions, ContextRouteDecision{
				ContextItemID: item.ID, Kind: string(item.Kind), Source: repositoryInvariantSource,
				ContentHash: item.ContentHash, InvariantSeverity: definition.Severity,
				Included: applicable, Reason: reason,
			})
		}
	}
	if c.contextRepo == nil || c.canonicalMemoryDisabled() {
		sort.SliceStable(route.Decisions, func(i, j int) bool { return route.Decisions[i].ContextItemID < route.Decisions[j].ContextItemID })
		return route, nil
	}
	ctx, querySnapshot := c.beginSharedQuerySnapshot(ctx)
	route.Bundle.querySnapshot = querySnapshot
	scope := c.contextScope()
	sessionItems, err := c.sharedSessionPromptItems(ctx, scope)
	if err != nil {
		return ContextRoute{}, err
	}
	sessionItems = c.withoutPriorSessionArchive(sessionItems)
	persistent, err := c.contextRepo.QuerySharedPersistentProjection(ctx, scope)
	if err != nil {
		return ContextRoute{}, err
	}
	sessionItems, persistent, err = c.applyPinnedRuleSnapshot(ctx, scope, sessionItems, persistent)
	if err != nil {
		return ContextRoute{}, err
	}
	runID := c.candidateRunID(request)
	eligibleSession := make([]contextstore.ContextItem, 0, len(sessionItems))
	for _, item := range sessionItems {
		item, err = activationItemFromRepository(ctx, c.contextRepo, item)
		if err != nil {
			return ContextRoute{}, fmt.Errorf("context item %s activation projection: %w", item.ID, err)
		}
		eligible, reason, eligibilityErr := EvaluateContextEligibility(item, request, runID, now)
		if eligibilityErr != nil {
			return ContextRoute{}, fmt.Errorf("context item %s activation: %w", item.ID, eligibilityErr)
		}
		route.Decisions = append(route.Decisions, ContextRouteDecision{ContextItemID: item.ID, Included: eligible, Reason: reason})
		if eligible {
			eligibleSession = append(eligibleSession, item)
		}
	}
	eligiblePersistent := make([]contextstore.ContextItem, 0, len(persistent))
	allowedPersistent := make(map[string]bool, len(persistent))
	for _, item := range persistent {
		item, err = activationItemFromRepository(ctx, c.contextRepo, item)
		if err != nil {
			return ContextRoute{}, fmt.Errorf("context item %s activation projection: %w", item.ID, err)
		}
		eligible, reason, eligibilityErr := EvaluateContextEligibility(item, request, runID, now)
		if eligibilityErr != nil {
			return ContextRoute{}, fmt.Errorf("context item %s activation: %w", item.ID, eligibilityErr)
		}
		if !eligible {
			route.Decisions = append(route.Decisions, ContextRouteDecision{ContextItemID: item.ID, Reason: reason})
			continue
		}
		eligiblePersistent = append(eligiblePersistent, item)
		allowedPersistent[item.ID] = true
	}
	ranking, err := c.rankSharedPersistentMemoryForRequest(ctx, request, eligiblePersistent, allowedPersistent)
	if err != nil {
		return ContextRoute{}, err
	}
	selected, scores, finalScores, aggregates := ranking.Selected, ranking.Scores, ranking.FinalScores, ranking.Aggregates
	route.Bundle.SharedPersistentSemantic = ranking.Semantic
	selectedLookup := make(map[string]bool, len(selected))
	for _, item := range selected {
		selectedLookup[item.ID] = true
	}
	for i := len(eligiblePersistent) - 1; i >= 0; i-- {
		item := eligiblePersistent[i]
		if mustSurviveSelection(item) && !selectedLookup[item.ID] {
			selected = append([]contextstore.ContextItem{item}, selected...)
			selectedLookup[item.ID] = true
			if scores == nil {
				scores = make(map[string]MemoryScoreParts)
			}
			if finalScores == nil {
				finalScores = make(map[string]float64)
			}
			scores[item.ID] = MemoryScoreParts{BaseRelevance: item.Confidence, Applicability: 1, Freshness: 1, TrustFactor: memoryTrustFactor(item.TrustLevel)}
			finalScores[item.ID] = item.Confidence
		}
	}
	selectedIDs := make(map[string]struct{}, len(selected))
	for _, item := range selected {
		selectedIDs[item.ID] = struct{}{}
		parts := scores[item.ID]
		route.Decisions = append(route.Decisions, ContextRouteDecision{ContextItemID: item.ID, Included: true, Reason: map[bool]ContextDecisionReason{true: ContextIncludedRequired, false: ContextIncludedRelevant}[item.MustKeep], BaseScore: parts.BaseRelevance, FinalScore: finalScores[item.ID]})
	}
	for _, item := range eligiblePersistent {
		if _, ok := selectedIDs[item.ID]; ok {
			continue
		}
		reason := ContextOmittedBelowThreshold
		if len(selected) >= c.effectiveMemoryRankingPolicy().InjectTopK {
			reason = ContextOmittedInjectLimit
		}
		route.Decisions = append(route.Decisions, ContextRouteDecision{ContextItemID: item.ID, Reason: reason})
	}
	sort.SliceStable(route.Decisions, func(i, j int) bool { return route.Decisions[i].ContextItemID < route.Decisions[j].ContextItemID })
	route.Bundle.SharedSession = eligibleSession
	route.Bundle.SharedPersistent = selected
	route.Bundle.SharedPersistentScores = scores
	route.Bundle.SharedPersistentFinalScores = finalScores
	route.Bundle.SharedPersistentAggregates = aggregates
	route.Bundle.SharedPersistentConflicts = c.openConflictsForItems(ctx, selected)
	observeContextSelection(ctx, request, selected)
	return route, nil
}
