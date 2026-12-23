package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	contextstore "github.com/kjelly/hufu/internal/context"
)

const memoryEventSchemaVersion = 1

var memoryReasonCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_:-]{0,63}$`)

type MemoryScoreParts struct {
	BaseRelevance           float64 `json:"base_relevance"`
	Applicability           float64 `json:"applicability,omitempty"`
	UtilityLowerBound       float64 `json:"utility_lower_bound,omitempty"`
	Freshness               float64 `json:"freshness,omitempty"`
	TrustFactor             float64 `json:"trust_factor,omitempty"`
	HarmfulUsePenalty       float64 `json:"harmful_use_penalty,omitempty"`
	StaleEnvironmentPenalty float64 `json:"stale_environment_penalty,omitempty"`
}

func (c *Coordinator) validateMemoryUseClaims(ctx context.Context, taskID string, result *TaskResult) error {
	if result == nil || len(result.MemoryUses) == 0 {
		return nil
	}
	// Attribution only feeds outcome-driven learning. With learning off no
	// manifest exists to bind a claim to, so the claim is dropped instead of
	// rejecting an otherwise valid result.
	if c != nil && c.session != nil && !memoryLearningEnabled(c.session.Config.MemoryLearning) {
		result.MemoryUses = nil
		return nil
	}
	if result.Source == "parsed_free_text" {
		return fmt.Errorf("free-text result cannot claim applied memory")
	}
	if c == nil || c.taskTracker == nil || c.contextRepo == nil {
		return fmt.Errorf("memory attribution requires an active canonical context repository")
	}
	if result.TaskID != "" && result.TaskID != taskID {
		return fmt.Errorf("memory attribution cannot cross task %q to %q", result.TaskID, taskID)
	}
	if cp, _ := ctx.Value(resultCollectionReadCheckpointKey{}).(*ResultCollectionCheckpoint); cp != nil && cp.TaskID == taskID {
		return c.validateCollectedMemoryUses(ctx, cp, result)
	}
	manifest, err := c.directMemoryAttributionManifest(ctx, taskID, result.Attempt, result.MemoryUses[0].RetrievalID)
	if err != nil {
		return err
	}
	return c.bindMemoryUseClaims(ctx, taskID, manifest.Agent, manifest.Attempt, manifest, result)
}

func (c *Coordinator) directMemoryAttributionManifest(ctx context.Context, taskID string, attempt int, retrievalID string) (*MemoryInjectionManifest, error) {
	if c == nil || c.taskTracker == nil || c.contextRepo == nil {
		return nil, fmt.Errorf("memory attribution requires an active canonical context repository")
	}
	if attempt <= 0 {
		attempt = c.currentTaskAttempt(taskID)
	}
	runID := c.executionRunID
	modelExecutionID := c.modelExecutionID
	_, recovering, err := c.originalNormalizationEvidence(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if recovering {
		identity, err := c.resultSubmissionEvidenceIdentity(ctx, taskID)
		if err != nil {
			return nil, err
		}
		runID = identity.RunID
		if metadata, ok := invocationMetadataFromContext(ctx); ok {
			if metadata.RunID != runID {
				return nil, fmt.Errorf("memory attribution source invocation does not match its original run")
			}
			modelExecutionID = metadata.ModelExecutionID
		}
	}
	if task := c.todoItemByID(taskID); task != nil {
		for i := range task.MemoryManifests {
			candidate := &task.MemoryManifests[i]
			if recovering && (retrievalID != "" && candidate.RetrievalID != retrievalID ||
				candidate.ModelExecutionID != "" && candidate.ModelExecutionID != modelExecutionID) {
				continue
			}
			if candidate.RunID == runID && candidate.Attempt == attempt && (!c.isModelFanoutLeaf(taskID) || candidate.ModelExecutionID == modelExecutionID) {
				if candidate.TaskID != taskID || task.Agent != "" && candidate.Agent != task.Agent {
					return nil, fmt.Errorf("memory attribution manifest identity mismatch")
				}
				return candidate, nil
			}
		}
	}
	return nil, fmt.Errorf("memory attribution has no manifest for task %q attempt %d", taskID, attempt)
}

func (c *Coordinator) bindMemoryUseClaims(ctx context.Context, taskID, taskAgent string, attempt int, manifest *MemoryInjectionManifest, result *TaskResult) error {
	// Identity is runtime-owned. submit_result does not expose an attempt field,
	// so seal the resolved current attempt onto the durable typed result before
	// usage events and receipts are produced.
	result.TaskID = taskID
	result.Attempt = attempt
	if manifest.TaskID != taskID || manifest.Attempt != attempt || (taskAgent != "" && manifest.Agent != taskAgent) {
		return fmt.Errorf("memory attribution manifest identity mismatch")
	}
	allowed := memoryUseManifestItems(manifest)
	seen := make(map[string]bool, len(result.MemoryUses))
	ids := make([]string, 0, len(result.MemoryUses))
	for i := range result.MemoryUses {
		use := &result.MemoryUses[i]
		// The prompt marks each injected record as id=context:<id> and never
		// shows the runtime-owned retrieval ID, so accept that spelling and
		// bind the attempt's retrieval when the claim omits it.
		use.ContextItemID = memoryContextItemID(use.ContextItemID)
		if use.RetrievalID == "" {
			use.RetrievalID = manifest.RetrievalID
		}
		if use.RetrievalID != manifest.RetrievalID {
			return fmt.Errorf("memory_uses[%d] retrieval_id is not valid for task %q attempt %d", i, taskID, attempt)
		}
		if _, ok := allowed[use.ContextItemID]; !ok {
			return fmt.Errorf("memory_uses[%d] context item %q was not injected", i, use.ContextItemID)
		}
		if seen[use.ContextItemID] {
			return fmt.Errorf("memory_uses contains duplicate context item %q", use.ContextItemID)
		}
		seen[use.ContextItemID] = true
		switch use.Disposition {
		case MemoryUseApplied, MemoryUseConsulted, MemoryUseRejected:
		default:
			return fmt.Errorf("memory_uses[%d] has invalid disposition %q", i, use.Disposition)
		}
		if use.Confidence < 0 || use.Confidence > 1 {
			return fmt.Errorf("memory_uses[%d] confidence must be in [0,1]", i)
		}
		if use.ReasonCode != "" && !memoryReasonCodePattern.MatchString(use.ReasonCode) {
			return fmt.Errorf("memory_uses[%d] reason_code must be a bounded opaque code", i)
		}
		ids = append(ids, use.ContextItemID)
	}
	return c.validateMemoryUseRecords(ctx, manifest.Agent, ids, allowed)
}

func memoryUseManifestItems(manifest *MemoryInjectionManifest) map[string]MemoryInjectionItem {
	items := make(map[string]MemoryInjectionItem, len(manifest.Items))
	for _, item := range manifest.Items {
		items[item.ContextItemID] = item
	}
	return items
}

func memoryContextItemID(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "context:")
}

type ruleRevisionEffectivenessChecker interface {
	CheckRuleRevisionEffective(context.Context, string) (bool, bool, error)
}

func (c *Coordinator) validateMemoryUseRecords(ctx context.Context, agentName string, ids []string, allowed map[string]MemoryInjectionItem) error {
	records, checker, closeFn, err := c.memoryUseRecords(ctx, agentName, ids)
	if err != nil {
		return fmt.Errorf("validate memory lifecycle: %w", err)
	}
	if closeFn != nil {
		defer closeFn()
	}
	byID := make(map[string]contextstore.ContextItem, len(records))
	for _, record := range records {
		byID[record.ID] = record
	}
	now := contextstore.EvaluationTime(ctx)
	// A pinned revision stays attributable after an unaccepted successor
	// supersedes it: it is still what this invocation was given.
	pinned := make(map[string]bool)
	if snap := c.ActiveRuleSnapshot(); snap != nil {
		for _, binding := range snap.Bindings {
			pinned[binding.RevisionID] = true
		}
	}
	for _, id := range ids {
		record, ok := byID[id]
		if !ok || record.Lifecycle != contextstore.LifecycleConfirmed || (record.SupersededBy != "" && !pinned[id]) ||
			(record.ExpiresAt != nil && !now.Before(*record.ExpiresAt)) ||
			(record.ValidFrom != nil && now.Before(*record.ValidFrom)) ||
			(record.ValidUntil != nil && !now.Before(*record.ValidUntil)) {
			return fmt.Errorf("memory context item %q is no longer eligible for attribution", id)
		}
		if checker != nil && !pinned[id] {
			isRule, effective, checkErr := checker.CheckRuleRevisionEffective(ctx, id)
			if checkErr != nil {
				return fmt.Errorf("validate memory rule revision: %w", checkErr)
			}
			if isRule && !effective {
				return fmt.Errorf("memory context item %q is no longer eligible for attribution", id)
			}
		}
		if bound := allowed[id]; bound.ContentHash != "" && record.ContentHash != bound.ContentHash {
			return fmt.Errorf("memory context item %q revision changed after injection", id)
		}
	}
	return nil
}

func (c *Coordinator) memoryUseRecords(ctx context.Context, agentName string, ids []string) ([]contextstore.ContextItem, ruleRevisionEffectivenessChecker, func(), error) {
	if c.contextRepo != nil {
		checker, _ := c.contextRepo.(ruleRevisionEffectivenessChecker)
		records, err := c.contextRepo.GetMany(ctx, ids)
		return records, checker, nil, err
	}
	// Recovery dry runs have no writable context repository. Check only the
	// manifest IDs that the historical worker's scope authorizes.
	def := c.agentDefByName(agentName)
	if def == nil {
		return nil, nil, nil, fmt.Errorf("memory attribution requires the original worker definition")
	}
	repo, err := contextstore.OpenSQLiteReadOnly(filepath.Join(c.session.Workspace, "context.sqlite"))
	if err != nil {
		return nil, nil, nil, err
	}
	scope := resolveWorkerScope(c.contextScope(), def, c.activeBranchID())
	records, err := repo.Query(ctx, contextstore.RepositoryQuery{Scope: scope, IDs: ids, Limit: len(ids)})
	if err != nil {
		_ = repo.Close()
		return nil, nil, nil, err
	}
	return records, repo, func() { _ = repo.Close() }, nil
}

func (c *Coordinator) emitMemoryUsageEvents(result *TaskResult) {
	if c == nil || result == nil || len(result.MemoryUses) == 0 {
		return
	}
	attempt := result.Attempt
	for _, use := range result.MemoryUses {
		var manifest *MemoryInjectionManifest
		occurrenceID := ""
		for _, task := range c.taskTracker.TodoList().Items() {
			if task == nil || task.ID != result.TaskID {
				continue
			}
			occurrenceID = memoryOccurrenceID(task)
			for i := range task.MemoryManifests {
				if task.MemoryManifests[i].Attempt == attempt && task.MemoryManifests[i].RetrievalID == use.RetrievalID {
					manifest = &task.MemoryManifests[i]
					break
				}
			}
		}
		if manifest == nil {
			continue
		}
		contentHash := ""
		for _, item := range manifest.Items {
			if item.ContextItemID == use.ContextItemID {
				contentHash = item.ContentHash
				break
			}
		}
		policy := c.session.Config.MemoryLearning
		payload := memoryEventPayload{SchemaVersion: memoryEventSchemaVersion, RetrievalID: use.RetrievalID, ContextItemID: use.ContextItemID, ContentHash: contentHash, PolicyVersion: manifest.PolicyVersion, ProjectID: c.contextScope().ProjectID, OccurrenceID: occurrenceID, ReasonCode: use.ReasonCode, PriorAlpha: policy.PriorAlpha, PriorBeta: policy.PriorBeta, UtilityPercentile: policy.UtilityPercentile}
		raw, _ := json.Marshal(struct {
			memoryEventPayload
			Disposition string  `json:"disposition"`
			Confidence  float64 `json:"confidence"`
		}{payload, use.Disposition, use.Confidence})
		key := memorySignalKey("usage", manifest, use.ContextItemID)
		event := RunEvent{Type: "memory_usage_recorded", Actor: manifest.Agent, TaskID: result.TaskID, Attempt: attempt, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), IdempotencyKey: key, Payload: raw}
		if emitted, err := c.emitEventOnce(key, event); err == nil && emitted {
			c.reduceMemoryEvent(event)
		}
	}
}

type MemoryInjectionItem struct {
	ContextItemID string           `json:"context_item_id"`
	ContentHash   string           `json:"content_hash,omitempty"`
	Source        string           `json:"source"`
	Rank          int              `json:"rank"`
	TokenCount    int              `json:"token_count,omitempty"`
	BaseScore     float64          `json:"base_score"`
	FinalScore    float64          `json:"final_score"`
	ScoreParts    MemoryScoreParts `json:"score_parts"`
}

type MemoryInjectionManifest struct {
	RetrievalID      string `json:"retrieval_id"`
	RunID            string `json:"run_id"`
	TaskID           string `json:"task_id"`
	Attempt          int    `json:"attempt"`
	Agent            string `json:"agent"`
	ModelExecutionID string `json:"model_execution_id,omitempty"`
	PolicyVersion    string `json:"policy_version"`
	// QueryHash is the privacy-safe identity of the retrieval query that
	// selected the injected items. It binds the retrieval ID to the exact
	// policy/query that produced the prompt, so explain-memory can return a
	// retrieval ID only when it matches the request being explained (spec §5.1,
	// §7 HF-MEM4-005). Older manifests omit it.
	QueryHash   string                     `json:"query_hash,omitempty"`
	Query       *ContextQueryAttribution   `json:"context_query,omitempty"`
	Items       []MemoryInjectionItem      `json:"items"`
	Semantic    *SemanticRetrievalIdentity `json:"semantic_retrieval,omitempty"`
	Fingerprint string                     `json:"fingerprint"`
	CreatedAt   time.Time                  `json:"created_at"`
}

type MemoryLearningReport struct {
	Mode              agent.MemoryLearningMode `json:"mode"`
	PolicyVersion     string                   `json:"policy_version"`
	RetrievalCount    int                      `json:"retrieval_count"`
	ExposureCount     int                      `json:"exposure_count"`
	AppliedCount      int                      `json:"applied_count"`
	OutcomeCount      int                      `json:"outcome_count"`
	PendingRepairGaps int                      `json:"pending_repair_gaps"`
	ManualReviewGaps  int                      `json:"manual_review_gaps,omitzero"`
	// UnrepairableGaps counts unresolved append failures that left no
	// replayable event, so automatic repair can never resolve them.
	UnrepairableGaps int `json:"unrepairable_gaps,omitzero"`
	// EventCountsUnavailable distinguishes unreadable event data from true zero counts.
	EventCountsUnavailable bool `json:"event_counts_unavailable,omitzero"`
}

func (c *Coordinator) MemoryLearningReport() MemoryLearningReport {
	var report MemoryLearningReport
	if c == nil || c.session == nil {
		return report
	}
	report.Mode = c.session.Config.MemoryLearning.Mode
	report.PolicyVersion = c.session.Config.MemoryLearning.PolicyVersion
	if c.sessionData != nil {
		for _, gap := range c.sessionData.LearningGaps {
			switch {
			case isManualCreditReviewGap(gap):
				report.ManualReviewGaps++
			case !gap.PendingRepair:
			case isAutoRepairableGap(gap):
				report.PendingRepairGaps++
			default:
				report.UnrepairableGaps++
			}
		}
	}
	if c.eventStore == nil {
		report.EventCountsUnavailable = true
		return report
	}
	events, err := c.eventStore.QueryEvents(EventQuery{Types: []string{
		"memory_retrieved", "memory_usage_recorded", "memory_outcome_recorded",
	}})
	if err != nil {
		report.EventCountsUnavailable = true
		return report
	}
	retrievals := make(map[string]struct{})
	for _, event := range events {
		var payload memoryEventPayload
		_ = json.Unmarshal(event.Payload, &payload)
		switch event.Type {
		case "memory_retrieved":
			report.ExposureCount++
			if payload.RetrievalID != "" {
				retrievals[payload.RetrievalID] = struct{}{}
			}
		case "memory_usage_recorded":
			var usage struct {
				Disposition string `json:"disposition"`
			}
			_ = json.Unmarshal(event.Payload, &usage)
			if usage.Disposition == MemoryUseApplied {
				report.AppliedCount++
			}
		case "memory_outcome_recorded":
			report.OutcomeCount++
		}
	}
	report.RetrievalCount = len(retrievals)
	return report
}

type memoryEventPayload struct {
	SchemaVersion     int     `json:"schema_version"`
	RetrievalID       string  `json:"retrieval_id,omitempty"`
	ContextItemID     string  `json:"context_item_id,omitempty"`
	ContentHash       string  `json:"content_hash,omitempty"`
	PolicyVersion     string  `json:"policy_version,omitempty"`
	ProjectID         string  `json:"project_id,omitempty"`
	OccurrenceID      string  `json:"occurrence_id,omitempty"` // keys independent-task counting; see memoryOccurrenceID
	ReasonCode        string  `json:"reason_code,omitempty"`
	EvidenceRef       string  `json:"evidence_ref,omitempty"`
	Source            string  `json:"source,omitempty"`
	Rank              int     `json:"rank,omitempty"`
	BaseScore         float64 `json:"base_score,omitempty"`
	FinalScore        float64 `json:"final_score,omitempty"`
	Fingerprint       string  `json:"fingerprint,omitempty"`
	TokenCount        int     `json:"token_count,omitempty"`
	PriorAlpha        float64 `json:"prior_alpha,omitempty"`
	PriorBeta         float64 `json:"prior_beta,omitempty"`
	UtilityPercentile float64 `json:"utility_percentile,omitempty"`
}

// memoryOccurrenceID names one task occurrence for independent-task counting.
// Todo IDs restart at "1" in every fresh run, so a bare ID merges unrelated
// tasks. A todo keeps its memory manifests in order across retries and
// resume, so the run of its first manifest plus the todo ID is stable for the
// occurrence and differs between runs.
func memoryOccurrenceID(item *TodoItem) string {
	if item == nil || len(item.MemoryManifests) == 0 || item.MemoryManifests[0].RunID == "" {
		return ""
	}
	return item.MemoryManifests[0].RunID + "/" + item.ID
}

func memoryLearningEnabled(policy agent.MemoryLearningPolicy) bool {
	switch policy.Mode {
	case agent.MemoryLearningObserve, agent.MemoryLearningShadow, agent.MemoryLearningActive:
		return true
	default:
		return false
	}
}

func buildMemoryInjectionManifest(compiled CompiledContext, runID, taskID string, attempt int, agentName, query string, policy agent.MemoryLearningPolicy) *MemoryInjectionManifest {
	return buildMemoryInjectionManifestFromContextManifest(compiled, nil, runID, taskID, attempt, agentName, query, policy)
}

// buildMemoryInjectionManifestFromContextManifest preserves the legacy
// learning/outcome contract while making the general manifest the sole owner
// of selection and ordering. Compiled items only enrich the selected IDs with
// score parts required by existing attribution; they cannot add an item.
func buildMemoryInjectionManifestFromContextManifest(compiled CompiledContext, general *ContextInjectionManifest, runID, taskID string, attempt int, agentName, query string, policy agent.MemoryLearningPolicy, fanoutModel ...string) *MemoryInjectionManifest {
	if !memoryLearningEnabled(policy) {
		return nil
	}
	compiledByID := make(map[string]ContextItem)
	for _, included := range compiled.IncludedItems {
		if strings.HasPrefix(included.ID, "context:") {
			compiledByID[strings.TrimPrefix(included.ID, "context:")] = included
		}
	}
	selectedIDs := make([]string, 0, len(compiledByID))
	if general != nil {
		for _, item := range general.Items {
			if item.Included {
				if _, ok := compiledByID[item.ID]; ok {
					selectedIDs = append(selectedIDs, item.ID)
				}
			}
		}
	} else {
		for _, included := range compiled.IncludedItems {
			if strings.HasPrefix(included.ID, "context:") {
				selectedIDs = append(selectedIDs, strings.TrimPrefix(included.ID, "context:"))
			}
		}
	}
	items := make([]MemoryInjectionItem, 0)
	seen := make(map[string]bool)
	for _, contextItemID := range selectedIDs {
		if seen[contextItemID] {
			continue
		}
		seen[contextItemID] = true
		included := compiledByID[contextItemID]
		base := included.BaseScore
		if base == 0 {
			base = included.Confidence
		}
		final := included.FinalScore
		if final == 0 {
			final = base
		}
		parts := included.ScoreParts
		if parts.BaseRelevance == 0 {
			parts.BaseRelevance = base
		}
		tokenCount := included.TokenCount
		if tokenCount <= 0 {
			tokenCount = max(1, len([]rune(included.Content))/4)
		}
		items = append(items, MemoryInjectionItem{
			ContextItemID: contextItemID, ContentHash: included.DedupKey, Source: included.Source,
			Rank: len(items) + 1, TokenCount: tokenCount, BaseScore: base, FinalScore: final, ScoreParts: parts,
		})
	}
	if len(items) == 0 {
		return nil
	}
	orderedBindings := make([]string, len(items))
	for i := range items {
		orderedBindings[i] = items[i].ContextItemID + "\x1e" + items[i].ContentHash
	}
	identity := strings.Join([]string{runID, taskID, agentName, policy.PolicyVersion, strings.Join(orderedBindings, "\x00")}, "\x1f")
	semantic := (*SemanticRetrievalIdentity)(nil)
	if general != nil {
		semantic = cloneSemanticRetrievalIdentity(general.Semantic)
	}
	if semantic != nil {
		semanticJSON, _ := json.Marshal(semantic)
		identity += "\x1fsemantic_retrieval\x1f" + string(semanticJSON)
	}
	queryHash := hashContentKey(query)
	modelExecutionID := ""
	if len(fanoutModel) > 0 {
		modelExecutionID = fanoutModel[0]
	}
	var queryAttribution *ContextQueryAttribution
	if general != nil && general.Query != nil {
		queryHash = hashQueryAttribution(*general.Query)
		queryAttribution = cloneContextQueryAttribution(general.Query)
		identity += "\x1fcontext_query\x1f" + queryHash
		modelExecutionID = general.ModelExecutionID
	}
	if modelExecutionID != "" {
		identity += "\x1fmodel_execution\x1f" + modelExecutionID + "\x1f" + strconv.Itoa(attempt)
	}
	sum := sha256.Sum256([]byte(identity))
	fingerprint := hex.EncodeToString(sum[:])
	return &MemoryInjectionManifest{
		RetrievalID: "retrieval-" + fingerprint[:20], RunID: runID, TaskID: taskID,
		Attempt: attempt, Agent: agentName, ModelExecutionID: modelExecutionID, PolicyVersion: policy.PolicyVersion,
		QueryHash: queryHash, Query: queryAttribution, Items: items, Semantic: semantic,
		Fingerprint: fingerprint, CreatedAt: time.Now().UTC(),
	}
}

func (c *Coordinator) memoryFanoutModelExecutionID(taskID string) string {
	if c.isModelFanoutLeaf(taskID) {
		return c.modelExecutionID
	}
	return ""
}

func memorySignalKey(signal string, manifest *MemoryInjectionManifest, contextItemID string) string {
	return fmt.Sprintf("memory:%s:%s:%s:%d:%s:%s", signal, manifest.RunID, manifest.TaskID, manifest.Attempt, manifest.RetrievalID, contextItemID)
}

// persistMemoryManifest establishes the attempt-scoped attribution boundary
// before a model call. SaveSession errors are returned to the dispatch path;
// a worker is never started with an unverifiable manifest.
func (c *Coordinator) persistMemoryManifest(manifest *MemoryInjectionManifest) error {
	if manifest == nil {
		return nil
	}
	if c.isModelFanoutLeaf(manifest.TaskID) {
		if err := c.modelFanout.parent.persistMemoryManifest(manifest); err != nil {
			return err
		}
		return c.taskTracker.TodoList().SetMemoryManifest(manifest.TaskID, manifest)
	}
	if c == nil || c.taskTracker == nil || c.sessionData == nil || c.session == nil {
		return fmt.Errorf("persist memory manifest: coordinator session is unavailable")
	}
	if err := c.taskTracker.TodoList().SetMemoryManifest(manifest.TaskID, manifest); err != nil {
		return err
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		sd.Tasks = c.taskTracker.TodoList().Items()
		return nil
	}); err != nil {
		return err
	}
	if err := c.persistSession("persist memory manifest checkpoint"); err != nil {
		return fmt.Errorf("persist memory manifest checkpoint: %w", err)
	}
	c.emitMemoryRetrievalEvents(manifest)
	return nil
}

func (c *Coordinator) emitMemoryRetrievalEvents(manifest *MemoryInjectionManifest) {
	if c == nil || manifest == nil {
		return
	}
	emittedCount := 0
	for _, item := range manifest.Items {
		projectID := ""
		if c.session != nil {
			projectID = c.contextScope().ProjectID
		}
		payload := memoryEventPayload{
			SchemaVersion: memoryEventSchemaVersion, RetrievalID: manifest.RetrievalID,
			ContextItemID: item.ContextItemID, ContentHash: item.ContentHash, PolicyVersion: manifest.PolicyVersion,
			ProjectID: projectID,
			Source:    item.Source, Rank: item.Rank, BaseScore: item.BaseScore,
			FinalScore: item.FinalScore, Fingerprint: manifest.Fingerprint, TokenCount: item.TokenCount,
		}
		if c.session != nil {
			policy := c.session.Config.MemoryLearning
			payload.PriorAlpha, payload.PriorBeta, payload.UtilityPercentile = policy.PriorAlpha, policy.PriorBeta, policy.UtilityPercentile
		}
		if item.ScoreParts.StaleEnvironmentPenalty > 0 {
			payload.ReasonCode = "stale_environment"
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			continue
		}
		key := memorySignalKey("retrieved", manifest, item.ContextItemID)
		event := RunEvent{
			Type: "memory_retrieved", Actor: "runtime", TaskID: manifest.TaskID,
			Attempt: manifest.Attempt, Timestamp: manifest.CreatedAt.Format(time.RFC3339Nano), IdempotencyKey: key, Payload: raw,
		}
		emitted, err := c.emitEventOnce(key, event)
		if err != nil {
			// The manifest remains authoritative and checkpointed. The event gap
			// is repairable without replaying the worker, so dispatch may proceed.
			continue
		}
		if emitted {
			c.reduceMemoryEvent(event)
			emittedCount++
		}
	}
	if emittedCount > 0 {
		c.report(c.newEvent("memory_learning").withAgent(manifest.Agent).withMessage(fmt.Sprintf("memory policy %s: %d exposure(s)", manifest.PolicyVersion, emittedCount)))
	}
}

func cloneMemoryInjectionManifest(src *MemoryInjectionManifest) *MemoryInjectionManifest {
	if src == nil {
		return nil
	}
	clone := *src
	clone.Items = append([]MemoryInjectionItem(nil), src.Items...)
	clone.Semantic = cloneSemanticRetrievalIdentity(src.Semantic)
	clone.Query = cloneContextQueryAttribution(src.Query)
	return &clone
}
