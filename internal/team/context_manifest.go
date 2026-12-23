package team

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/utils"
)

const ContextManifestSchemaVersion = 2

type ContextManifestItem struct {
	ID                   string                              `json:"id"`
	Kind                 string                              `json:"kind"`
	Source               string                              `json:"source,omitempty"`
	Included             bool                                `json:"included"`
	Reason               ContextDecisionReason               `json:"reason"`
	Tokens               int                                 `json:"tokens"`
	Compressed           bool                                `json:"compressed,omitempty"`
	BaseScore            float64                             `json:"base_score,omitempty"`
	FinalScore           float64                             `json:"final_score,omitempty"`
	DisclosureLevel      string                              `json:"disclosure_level,omitempty"`
	ContentHash          string                              `json:"content_hash,omitempty"`
	InvariantSeverity    InvariantSeverity                   `json:"invariant_severity,omitempty"`
	KnowledgeState       KnowledgeState                      `json:"knowledge_state,omitempty"`
	DependencyResultView *DependencyResultViewAttribution    `json:"dependency_result_view,omitempty"`
	HistoricalResult     *HistoricalResultContextAttribution `json:"historical_result,omitempty"`
}

type ContextInjectionManifest struct {
	SchemaVersion             int                        `json:"schema_version"`
	RequestID                 string                     `json:"request_id"`
	RequestHash               string                     `json:"request_hash"`
	RunID                     string                     `json:"run_id"`
	TaskID                    string                     `json:"task_id,omitempty"`
	Attempt                   int                        `json:"attempt"`
	Agent                     string                     `json:"agent"`
	AgentRole                 string                     `json:"agent_role,omitempty"`
	ModelExecutionID          string                     `json:"model_execution_id,omitempty"`
	Environment               string                     `json:"environment,omitempty"`
	Phase                     Phase                      `json:"phase"`
	Trigger                   ContextTrigger             `json:"trigger"`
	Purpose                   string                     `json:"purpose,omitempty"`
	ParentTrigger             ContextTrigger             `json:"parent_trigger,omitempty"`
	ParentRequestID           string                     `json:"parent_request_id,omitempty"`
	ParentManifestFingerprint string                     `json:"parent_manifest_fingerprint,omitempty"`
	ModelCalled               bool                       `json:"model_called"`
	Outcome                   string                     `json:"outcome,omitempty"`
	ToolCallID                string                     `json:"tool_call_id,omitempty"`
	FailureClass              string                     `json:"failure_class,omitempty"`
	Items                     []ContextManifestItem      `json:"items"`
	OverBudget                bool                       `json:"over_budget,omitzero"`
	Semantic                  *SemanticRetrievalIdentity `json:"semantic_retrieval,omitempty"`
	Query                     *ContextQueryAttribution   `json:"query_attribution,omitempty"`
	Fingerprint               string                     `json:"fingerprint"`
	CreatedAt                 time.Time                  `json:"created_at"`
}

func manifestItemID(id string) string { return strings.TrimPrefix(id, "context:") }

func BuildContextInjectionManifest(request ContextRequest, compiled CompiledContext, decisions []ContextRouteDecision, agentName string, createdAt time.Time, policy agent.MemoryLearningPolicy) (ContextInjectionManifest, error) {
	decisionByID := make(map[string]ContextRouteDecision, len(decisions))
	for _, decision := range decisions {
		decisionByID[manifestItemID(decision.ContextItemID)] = decision
	}
	items := make([]ContextManifestItem, 0, len(compiled.IncludedItems)+len(compiled.OmittedItems)+len(decisions))
	seen := make(map[string]bool)
	appendCompiled := func(item ContextItem, included bool) error {
		id := manifestItemID(item.ID)
		reason := ContextIncludedRelevant
		if item.Required {
			reason = ContextIncludedRequired
		}
		if !included {
			reason = ContextOmittedBudget
			for _, kept := range compiled.IncludedItems {
				if kept.NormalizedDedupKey() == item.NormalizedDedupKey() {
					reason = ContextOmittedDuplicate
					break
				}
			}
		}
		decision := decisionByID[id]
		if decision.Reason != "" && included == decision.Included {
			reason = decision.Reason
		}
		decision = queryCompilerManifestScores(compiled, item, decision)
		manifestItem := ContextManifestItem{ID: id, Kind: item.Kind, Source: item.Source, Included: included, Reason: reason, Tokens: item.TokenCount, Compressed: item.Compressed, BaseScore: decision.BaseScore, FinalScore: decision.FinalScore, DisclosureLevel: contextDisclosureLevel(item.Kind)}
		if item.Kind == "dependency_result" || item.Kind == "previous_response" {
			manifestItem.ContentHash = hashContentKey(item.Content)
		}
		if err := attachHistoricalResultManifestItem(&manifestItem, item, included); err != nil {
			return err
		}
		if err := attachDependencyResultViewManifestItem(&manifestItem, item, included); err != nil {
			return err
		}
		if item.Kind == string(contextstore.ContextInvariant) {
			if item.Source != repositoryInvariantSource || !validFullContentHash(item.InvariantContentHash) || !validInvariantVerificationSeverity(item.InvariantSeverity) {
				return fmt.Errorf("context manifest invariant %q has invalid compiler attribution", id)
			}
			if decision.Kind != "" && (decision.Kind != item.Kind || decision.Source != item.Source || decision.ContentHash != item.InvariantContentHash || decision.InvariantSeverity != item.InvariantSeverity) {
				return fmt.Errorf("context manifest invariant %q route attribution does not match compiler attribution", id)
			}
			manifestItem.ContentHash = item.InvariantContentHash
			manifestItem.InvariantSeverity = item.InvariantSeverity
		} else if included {
			if state, ok := classifyKnowledgeState(normalizedContextAuthority(item), item.Aggregate, createdAt, policy, len(item.ConflictIDs) > 0); ok && validKnowledgeState(state) {
				manifestItem.KnowledgeState = state
			}
		}
		items = append(items, manifestItem)
		seen[id] = true
		return nil
	}
	for _, item := range compiled.IncludedItems {
		if err := appendCompiled(item, true); err != nil {
			return ContextInjectionManifest{}, err
		}
	}
	for _, item := range compiled.OmittedItems {
		if err := appendCompiled(item, false); err != nil {
			return ContextInjectionManifest{}, err
		}
	}
	for _, filtered := range compiled.FilteredItems {
		id := manifestItemID(filtered.ID)
		if seen[id] {
			continue
		}
		decision := decisionByID[id]
		items = append(items, ContextManifestItem{ID: id, Kind: filtered.Kind, Source: filtered.Source, Reason: filtered.Reason, BaseScore: decision.BaseScore, FinalScore: decision.FinalScore})
		seen[id] = true
	}
	for _, decision := range decisions {
		id := manifestItemID(decision.ContextItemID)
		if seen[id] {
			continue
		}
		decision = unmaterializedContextDecision(decision, compiled.Query)
		manifestItem := ContextManifestItem{ID: id, Kind: decision.Kind, Source: decision.Source, Included: decision.Included, Reason: decision.Reason, BaseScore: decision.BaseScore, FinalScore: decision.FinalScore}
		if manifestItem.Kind == "" {
			manifestItem.Kind = "canonical_memory"
		}
		if manifestItem.Kind == string(contextstore.ContextInvariant) {
			if manifestItem.Source != repositoryInvariantSource || !validFullContentHash(decision.ContentHash) || !validInvariantVerificationSeverity(decision.InvariantSeverity) {
				return ContextInjectionManifest{}, fmt.Errorf("context manifest invariant %q has invalid route attribution", id)
			}
			manifestItem.ContentHash = decision.ContentHash
			manifestItem.InvariantSeverity = decision.InvariantSeverity
		}
		items = append(items, manifestItem)
	}
	manifest := ContextInjectionManifest{SchemaVersion: ContextManifestSchemaVersion, RequestID: request.RequestID, RequestHash: request.Fingerprint(), RunID: request.RunID, TaskID: request.TaskID, Attempt: request.Attempt, Agent: agentName, AgentRole: request.AgentRole, ModelExecutionID: request.ModelExecutionID, Environment: request.EnvironmentFingerprint, Phase: request.Phase, Trigger: request.Trigger, Purpose: request.Purpose, ParentTrigger: request.ParentTrigger, ParentRequestID: request.ParentRequestID, ParentManifestFingerprint: request.ParentManifestFingerprint, ModelCalled: true, Outcome: "model_call", Items: items, OverBudget: compiled.OverBudget, Semantic: cloneSemanticRetrievalIdentity(compiled.Semantic), CreatedAt: createdAt.UTC()}
	if request.Failure != nil {
		if len(request.Failure.EvidenceRefs) > 0 {
			manifest.ToolCallID = request.Failure.EvidenceRefs[0]
		}
		manifest.FailureClass = request.Failure.ErrorClass
		if manifest.FailureClass == "" {
			manifest.FailureClass = string(request.Failure.Class)
		}
	}
	manifest.Fingerprint = contextManifestFingerprint(manifest)
	return finalizeContextManifestAttribution(manifest, compiled.Query)
}

// An absent compiler item cannot be counted as injected. Query evaluation
// retains its more specific injection-limit reason for historical memory.
func unmaterializedContextDecision(decision ContextRouteDecision, query *ContextQueryAttribution) ContextRouteDecision {
	if decision.Included {
		decision.Included, decision.Reason = false, ContextOmittedNotMaterialized
		if query != nil && decision.Kind != string(contextstore.ContextInvariant) {
			decision.Reason = ContextOmittedInjectLimit
		}
	}
	return decision
}

func validInvariantVerificationSeverity(severity InvariantSeverity) bool {
	return severity == InvariantSeverityError || severity == InvariantSeverityWarning || severity == InvariantSeverityInfo
}

func queryCompilerManifestScores(compiled CompiledContext, item ContextItem, decision ContextRouteDecision) ContextRouteDecision {
	if compiled.Query != nil && strings.HasPrefix(item.ID, "context:") {
		decision.BaseScore, decision.FinalScore = item.BaseScore, item.FinalScore
	}
	return decision
}

func (c *Coordinator) buildAndPersistContextManifest(request ContextRequest, compiled CompiledContext, decisions []ContextRouteDecision, agentName string, createdAt time.Time, diagnosticContexts ...context.Context) (ContextInjectionManifest, error) {
	manifest, err := BuildContextInjectionManifest(request, compiled, decisions, agentName, createdAt, c.session.Config.MemoryLearning)
	if err != nil {
		return ContextInjectionManifest{}, err
	}
	if err := c.persistContextManifest(&manifest, diagnosticContexts...); err != nil {
		return ContextInjectionManifest{}, err
	}
	return manifest, nil
}

// buildAndPersistPreparedContextManifest records context compiled for an
// already-dispatched request. It must not claim a second model call, and it
// keeps a distinct request identity so the consumed checkpoint manifest stays
// replayable.
func (c *Coordinator) buildAndPersistPreparedContextManifest(request ContextRequest, compiled CompiledContext, decisions []ContextRouteDecision, agentName string, createdAt time.Time, diagnosticContexts ...context.Context) (ContextInjectionManifest, error) {
	manifest, err := BuildContextInjectionManifest(request, compiled, decisions, agentName, createdAt, c.session.Config.MemoryLearning)
	if err != nil {
		return ContextInjectionManifest{}, err
	}
	manifest.ModelCalled = false
	manifest.Outcome = "prepared"
	manifest.Fingerprint = contextManifestFingerprint(manifest)
	if err := c.persistContextManifest(&manifest, diagnosticContexts...); err != nil {
		return ContextInjectionManifest{}, err
	}
	return manifest, nil
}

func contextDisclosureLevel(kind string) string {
	switch {
	case strings.HasPrefix(kind, "skill_summary"):
		return "1"
	case strings.HasPrefix(kind, "skill_section"):
		return "2"
	case strings.HasPrefix(kind, "skill_full"):
		return "3"
	case strings.HasPrefix(kind, "skill_"):
		return "0"
	default:
		return ""
	}
}

func contextManifestFingerprint(manifest ContextInjectionManifest) string {
	manifest.Fingerprint = ""
	manifest.CreatedAt = time.Time{}
	data, _ := json.Marshal(manifest)
	return hashContentKey(string(data))
}

type ContextManifestSummary struct {
	Requests              int                              `json:"requests"`
	ModelCalls            int                              `json:"model_calls"`
	Fallbacks             int                              `json:"fallbacks"`
	Included              int                              `json:"included"`
	Omitted               int                              `json:"omitted"`
	IncludedTokens        int                              `json:"included_tokens"`
	OmittedTokens         int                              `json:"omitted_tokens"`
	OmitReasons           map[string]int                   `json:"omit_reasons,omitempty"`
	Purposes              map[string]int                   `json:"purposes,omitempty"`
	Prepared              int                              `json:"prepared,omitzero"`
	DependencyResultViews []DependencyResultViewReport     `json:"dependency_result_views,omitempty"`
	HistoricalResults     []HistoricalResultDeliveryReport `json:"historical_results,omitempty"`
	HistoricalGrants      []HistoricalResultGrantReport    `json:"historical_grants,omitempty"`
	HistoricalGrantsError string                           `json:"historical_grants_error,omitempty"`
}

func SummarizeContextManifests(manifests []ContextInjectionManifest) ContextManifestSummary {
	summary := ContextManifestSummary{Requests: len(manifests), OmitReasons: make(map[string]int), Purposes: make(map[string]int)}
	for _, manifest := range manifests {
		if manifest.ModelCalled {
			summary.ModelCalls++
		} else if manifest.Outcome == "prepared" {
			summary.Prepared++
		} else {
			summary.Fallbacks++
		}
		if manifest.Purpose != "" {
			summary.Purposes[manifest.Purpose]++
		}
		for _, item := range manifest.Items {
			if projection := historicalResultDeliveryReport(manifest, item); projection != nil {
				summary.HistoricalResults = append(summary.HistoricalResults, *projection)
			}
			if projection := dependencyResultViewReport(manifest, item); projection != nil {
				summary.DependencyResultViews = append(summary.DependencyResultViews, *projection)
			}
			if item.Included {
				summary.Included++
				summary.IncludedTokens += item.Tokens
			} else {
				summary.Omitted++
				summary.OmittedTokens += item.Tokens
				summary.OmitReasons[string(item.Reason)]++
			}
		}
	}
	return summary
}

func ContextManifestsFromTodos(items []*TodoItem) []ContextInjectionManifest {
	var manifests []ContextInjectionManifest
	for _, item := range items {
		if item != nil {
			manifests = append(manifests, item.ContextManifests...)
		}
	}
	sort.SliceStable(manifests, func(i, j int) bool {
		if manifests[i].RunID != manifests[j].RunID {
			return manifests[i].RunID < manifests[j].RunID
		}
		if manifests[i].TaskID != manifests[j].TaskID {
			return manifests[i].TaskID < manifests[j].TaskID
		}
		if manifests[i].Attempt != manifests[j].Attempt {
			return manifests[i].Attempt < manifests[j].Attempt
		}
		if manifests[i].ModelExecutionID != manifests[j].ModelExecutionID {
			return manifests[i].ModelExecutionID < manifests[j].ModelExecutionID
		}
		return manifests[i].RequestID < manifests[j].RequestID
	})
	return manifests
}

func cloneContextInjectionManifest(manifest *ContextInjectionManifest) *ContextInjectionManifest {
	if manifest == nil {
		return nil
	}
	copyManifest := *manifest
	copyManifest.Items = append([]ContextManifestItem(nil), manifest.Items...)
	for i := range copyManifest.Items {
		copyManifest.Items[i].DependencyResultView = manifest.Items[i].DependencyResultView.Clone()
		copyManifest.Items[i].HistoricalResult = manifest.Items[i].HistoricalResult.Clone()
	}
	copyManifest.Semantic = cloneSemanticRetrievalIdentity(manifest.Semantic)
	if manifest.Query != nil {
		query := *manifest.Query
		query.Sources = slices.Clone(manifest.Query.Sources)
		copyManifest.Query = &query
	}
	return &copyManifest
}

func cloneContextInjectionManifests(manifests []ContextInjectionManifest) []ContextInjectionManifest {
	if len(manifests) == 0 {
		return nil
	}
	clones := make([]ContextInjectionManifest, len(manifests))
	for i := range manifests {
		clones[i] = *cloneContextInjectionManifest(&manifests[i])
	}
	return clones
}

func mergeContextInjectionManifests(existing, incoming []ContextInjectionManifest) []ContextInjectionManifest {
	merged := make([]ContextInjectionManifest, 0, len(existing)+len(incoming))
	index := make(map[string]int, len(existing)+len(incoming))
	appendOrReplace := func(manifest ContextInjectionManifest) {
		copyManifest := *cloneContextInjectionManifest(&manifest)
		key := manifest.RequestID + "\x00" + manifest.ModelExecutionID
		if at, ok := index[key]; ok {
			merged[at] = copyManifest
			return
		}
		index[key] = len(merged)
		merged = append(merged, copyManifest)
	}
	for _, manifest := range existing {
		appendOrReplace(manifest)
	}
	for _, manifest := range incoming {
		appendOrReplace(manifest)
	}
	sortContextInjectionManifests(merged)
	return merged
}

// sortContextInjectionManifests puts manifests in their canonical order:
// by attempt, then request ID. Event replay merges manifests in this order,
// while the live projection appends them as they are written, so every
// comparison of the two must sort first.
func sortContextInjectionManifests(manifests []ContextInjectionManifest) {
	sort.SliceStable(manifests, func(i, j int) bool {
		if manifests[i].Attempt != manifests[j].Attempt {
			return manifests[i].Attempt < manifests[j].Attempt
		}
		return manifests[i].RequestID < manifests[j].RequestID
	})
}

// persistContextManifest checkpoints the content-free attribution boundary
// before a model call. Task manifests are dual-written to the task event
// lineage; coordinator manifests are stored on the session and event store.
// persistContextManifest checkpoints the content-free attribution boundary
// before a model call. Task manifests are dual-written to the task event
// lineage; coordinator manifests are stored on the session and event store.
//
// Parallel task goroutines invoke this concurrently, so the read-modify-write
// of sessionData and the subsequent SaveSession are serialized through
// sessionMu: the mutation happens under the write lock, an independent
// snapshot is taken under the read lock, and SaveSession/emitEvent run outside
// the lock so the read lock SessionStore acquires cannot deadlock.
func (c *Coordinator) persistContextManifest(manifest *ContextInjectionManifest, diagnosticContexts ...context.Context) error {
	if manifest == nil {
		return nil
	}
	if c.isModelFanoutLeaf(manifest.TaskID) {
		if err := c.modelFanout.parent.persistContextManifest(manifest, diagnosticContexts...); err != nil {
			return err
		}
		return c.taskTracker.TodoList().SetContextManifest(manifest.TaskID, manifest)
	}
	if len(diagnosticContexts) > 0 {
		if finish := startContextStage(diagnosticContexts[0], manifest.RequestID, manifest.ModelExecutionID, "manifest"); finish != nil {
			defer finish()
		}
	}
	if c == nil || c.session == nil {
		return fmt.Errorf("persist context manifest: coordinator session is unavailable")
	}
	taskScoped := false
	// Task-scoped manifests update the todo list first. The todo list's
	// onChange callback calls saveCheckpoint, which acquires sessionMu, so
	// SetContextManifest must run OUTSIDE any sessionMu hold to avoid a
	// self-deadlock (Go's mutex is not reentrant). The coordinator-scoped
	// branch never touches the todo list, so it mutates under the lock.
	if manifest.TaskID != "" && c.taskTracker != nil && c.taskTracker.TodoList() != nil && c.taskTracker.TodoList().Has(manifest.TaskID) {
		if err := c.taskTracker.TodoList().SetContextManifest(manifest.TaskID, manifest); err != nil {
			return err
		}
		taskScoped = true
		// onChange already checkpointed the todo-list state; mirror the same
		// items into sessionData under the lock so this manifest's snapshot is
		// the one persisted below.
		items := c.taskTracker.TodoList().Items()
		_ = c.mutateSessionData(func(sd *SessionData) error {
			sd.Tasks = items
			return nil
		})
	} else if err := c.mutateSessionData(func(sd *SessionData) error {
		// Auxiliary and task-less recovery calls are durable coordinator-scope
		// model decisions. They deliberately do not manufacture a Todo item; the
		// session/event lineage remains their canonical replay projection.
		replaced := false
		for i := range sd.CoordinatorContextManifests {
			if sameContextManifestIdentity(sd.CoordinatorContextManifests[i], *manifest) {
				sd.CoordinatorContextManifests[i] = *cloneContextInjectionManifest(manifest)
				replaced = true
				break
			}
		}
		if !replaced {
			sd.CoordinatorContextManifests = append(sd.CoordinatorContextManifests, *cloneContextInjectionManifest(manifest))
		}
		return nil
	}); err != nil {
		return err
	}
	if taskScoped {
		if err := c.persistSession("persist context manifest checkpoint"); err != nil {
			return err
		}
		payload := map[string]any{"id": manifest.TaskID, "context_manifests": []ContextInjectionManifest{*manifest}}
		if err := c.emitEvent("task_context_manifest", manifest.Agent, manifest.TaskID, payload); err != nil {
			return fmt.Errorf("persist context manifest event: %w", err)
		}
		if err := c.recordContextSelectionObservations(manifest); err != nil {
			return err
		}
		c.reportContextRouted(manifest)
		return nil
	}
	if err := c.persistSession("persist coordinator context manifest checkpoint"); err != nil {
		return err
	}
	if err := c.emitEvent("context_manifest", manifest.Agent, "", manifest); err != nil {
		return fmt.Errorf("persist coordinator context manifest event: %w", err)
	}
	if err := c.recordContextSelectionObservations(manifest); err != nil {
		return err
	}
	c.reportContextRouted(manifest)
	return nil
}

func sameContextManifestIdentity(a, b ContextInjectionManifest) bool {
	return a.RequestID == b.RequestID && a.ModelExecutionID == b.ModelExecutionID
}

func (c *Coordinator) reportContextRouted(manifest *ContextInjectionManifest) {
	if c == nil || manifest == nil {
		return
	}
	included, omitted, includedTokens := 0, 0, 0
	omitReasons := make(map[string]int)
	for _, item := range manifest.Items {
		if item.Included {
			included++
			includedTokens += item.Tokens
		} else {
			omitted++
			omitReasons[string(item.Reason)]++
		}
	}
	reasons := make([]string, 0, len(omitReasons))
	for reason, count := range omitReasons {
		reasons = append(reasons, fmt.Sprintf("%s:%d", reason, count))
	}
	sort.Strings(reasons)
	state := "called"
	if !manifest.ModelCalled {
		state = "fallback/no-model"
	}
	message := fmt.Sprintf("context routed: request=%s attempt=%d %s/%s included=%d tokens=%d omitted=%d reasons=%s state=%s", manifest.RequestID, manifest.Attempt, manifest.Trigger, manifest.Purpose, included, includedTokens, omitted, strings.Join(reasons, ","), state)
	if manifest.OverBudget {
		message += " over_budget=true"
	}
	c.report(c.newEvent("context_routed").withAgent(manifest.Agent).withTodoID(manifest.TaskID).withMessage(message))
}

type contextOutcomeRecorder interface {
	RecordContextOutcomeObservation(context.Context, contextstore.ContextOutcomeObservation) (bool, error)
}

// contextOutcomeObservation preserves the full injection identity on every
// outcome row. The idempotency key remains opaque; consumers can instead join
// the observation to a replayable manifest through these typed fields.
func contextOutcomeObservation(manifest *ContextInjectionManifest, contextItemID, outcome, verificationOutcome string) contextstore.ContextOutcomeObservation {
	observation := contextstore.ContextOutcomeObservation{
		ContextItemID:       contextItemID,
		Phase:               string(manifest.Phase),
		Trigger:             string(manifest.Trigger),
		AgentRole:           manifest.AgentRole,
		Environment:         manifest.Environment,
		Outcome:             outcome,
		RequestID:           manifest.RequestID,
		ManifestFingerprint: manifest.Fingerprint,
		RunID:               manifest.RunID,
		TaskID:              manifest.TaskID,
		Attempt:             manifest.Attempt,
		ModelExecutionID:    manifest.ModelExecutionID,
		VerificationOutcome: verificationOutcome,
		AcceptanceOutcome:   "not_assessed",
		JudgeOutcome:        "not_assessed",
		SkepticOutcome:      "not_assessed",
		ObservedAt:          time.Now().UTC(),
	}
	if manifest.Trigger == ContextTriggerJudge {
		observation.JudgeOutcome = manifest.Outcome
	}
	if manifest.Trigger == ContextTriggerSkeptic {
		observation.SkepticOutcome = manifest.Outcome
	}
	return observation
}

func (c *Coordinator) recordContextSelectionObservations(manifest *ContextInjectionManifest) error {
	recorder, ok := c.contextRepo.(contextOutcomeRecorder)
	if !ok || manifest == nil {
		return nil
	}
	policyRevision := c.session.Config.MemoryLearning.PolicyVersion
	for _, item := range manifest.Items {
		if !item.Included || item.ID == "" || (item.Source != "shared_persistent" && item.Source != "shared_session" && item.Source != "context_get") {
			continue
		}
		observation := contextOutcomeObservation(manifest, item.ID, "selected", "not_assessed")
		observation.IdempotencyKey = manifest.Fingerprint + ":" + item.ID + ":selected"
		observation.PolicyRevision = policyRevision
		observation.ObservedAt = manifest.CreatedAt
		if _, err := recorder.RecordContextOutcomeObservation(context.Background(), observation); err != nil {
			return fmt.Errorf("record context selection observation: %w", err)
		}
	}
	return nil
}

// recordContextToolConsulted records an actual context_get disclosure. A
// selected item is not necessarily read by a worker; this separate event is
// emitted before the tool response reveals the bounded content.
func (c *Coordinator) recordContextToolConsulted(manifest *ContextInjectionManifest, contextItemID string) error {
	recorder, ok := c.contextRepo.(contextOutcomeRecorder)
	if !ok || manifest == nil || strings.TrimSpace(contextItemID) == "" {
		return nil
	}
	observation := contextOutcomeObservation(manifest, contextItemID, "tool_consulted", "not_assessed")
	observation.IdempotencyKey = manifest.Fingerprint + ":" + contextItemID + ":tool_consulted"
	if c.session != nil {
		observation.PolicyRevision = c.session.Config.MemoryLearning.PolicyVersion
	}
	if _, err := recorder.RecordContextOutcomeObservation(context.Background(), observation); err != nil {
		return fmt.Errorf("record context tool consultation: %w", err)
	}
	return nil
}

// recordContextAcceptanceObservations closes the outcome loop after the sole
// global acceptance authority has decided. It never reuses raw context
// content: every row refers back to the exact persisted manifest instead.
func (c *Coordinator) recordContextAcceptanceObservations(ctx context.Context, acceptance *AcceptanceResult) error {
	if c == nil || c.session == nil {
		return nil
	}
	recorder, ok := c.contextRepo.(contextOutcomeRecorder)
	if !ok {
		return nil
	}
	acceptanceOutcome := string(AcceptanceNotConfigured)
	if acceptance != nil {
		acceptanceOutcome = string(acceptance.EffectiveState())
	}
	var manifests []ContextInjectionManifest
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		manifests = append(manifests, ContextManifestsFromTodos(c.taskTracker.TodoList().Items())...)
	}
	c.viewSessionData(func(sd *SessionData) {
		manifests = append(manifests, sd.CoordinatorContextManifests...)
	})
	policyRevision := c.session.Config.MemoryLearning.PolicyVersion
	for i := range manifests {
		manifest := &manifests[i]
		for _, item := range manifest.Items {
			if !item.Included || item.ID == "" || (item.Source != "shared_persistent" && item.Source != "shared_session" && item.Source != "context_get") {
				continue
			}
			observation := contextOutcomeObservation(manifest, item.ID, "acceptance_assessed", "not_assessed")
			observation.IdempotencyKey = manifest.Fingerprint + ":" + item.ID + ":acceptance:" + acceptanceOutcome
			observation.PolicyRevision = policyRevision
			observation.AcceptanceOutcome = acceptanceOutcome
			if _, err := recorder.RecordContextOutcomeObservation(ctx, observation); err != nil {
				return fmt.Errorf("record context acceptance observation: %w", err)
			}
		}
	}
	return nil
}

// recordAuxiliaryContextSignal links a judge or skeptic result to only the
// canonical items that the corresponding invocation actually included. The
// reviewer prompt normally has no shared memory by design, in which case this
// deliberately records nothing rather than manufacturing exposure evidence.
func (c *Coordinator) recordAuxiliaryContextSignal(taskID, purpose, eventKind, signal string) error {
	if c == nil || c.session == nil {
		return nil
	}
	recorder, ok := c.contextRepo.(contextOutcomeRecorder)
	if !ok {
		return nil
	}
	var manifests []ContextInjectionManifest
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil && taskID != "" {
		for _, item := range c.taskTracker.TodoList().Items() {
			if item != nil && item.ID == taskID {
				manifests = append(manifests, item.ContextManifests...)
				break
			}
		}
	}
	c.viewSessionData(func(sd *SessionData) {
		for _, manifest := range sd.CoordinatorContextManifests {
			if taskID == "" || manifest.TaskID == taskID || manifest.TaskID == "auxiliary-"+purpose {
				manifests = append(manifests, manifest)
			}
		}
	})
	policyRevision := c.session.Config.MemoryLearning.PolicyVersion
	for i := range manifests {
		manifest := &manifests[i]
		if manifest.Purpose != purpose || !manifest.ModelCalled {
			continue
		}
		for _, item := range manifest.Items {
			if !item.Included || item.ID == "" || (item.Source != "shared_persistent" && item.Source != "shared_session" && item.Source != "context_get") {
				continue
			}
			observation := contextOutcomeObservation(manifest, item.ID, eventKind, "not_assessed")
			observation.IdempotencyKey = manifest.Fingerprint + ":" + item.ID + ":" + eventKind + ":" + signal
			observation.PolicyRevision = policyRevision
			switch purpose {
			case "judge":
				observation.JudgeOutcome = signal
			case "skeptic":
				observation.SkepticOutcome = signal
			}
			if _, err := recorder.RecordContextOutcomeObservation(context.Background(), observation); err != nil {
				return fmt.Errorf("record %s context signal: %w", purpose, err)
			}
		}
	}
	return nil
}

func (c *Coordinator) ContextManifestReport() ContextManifestSummary {
	if c == nil {
		return ContextManifestSummary{}
	}
	var manifests []ContextInjectionManifest
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		manifests = append(manifests, ContextManifestsFromTodos(c.taskTracker.TodoList().Items())...)
	}
	c.viewSessionData(func(sd *SessionData) {
		manifests = append(manifests, sd.CoordinatorContextManifests...)
	})
	summary := SummarizeContextManifests(manifests)
	var hasGrant bool
	c.viewSessionData(func(sd *SessionData) { hasGrant = sd.HistoricalResultGrants != nil })
	if hasGrant || len(summary.HistoricalResults) > 0 {
		grants, err := c.HistoricalResultGrantReport(context.Background())
		if err != nil {
			summary.HistoricalGrantsError = utils.RedactSecrets(err.Error())
		} else {
			summary.HistoricalGrants = grants
		}
	}
	return summary
}
