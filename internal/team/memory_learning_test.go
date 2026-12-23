package team

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	contextstore "github.com/kjelly/hufu/internal/context"
)

func TestOnlyCompilerIncludedItemsBecomeExposures(t *testing.T) {
	t.Parallel()
	policy := agent.DefaultMemoryLearningPolicy()
	policy.Mode = agent.MemoryLearningObserve
	compiled := CompiledContext{IncludedItems: []ContextItem{
		{ID: "current_task", Source: "task"},
		{ID: "context:included", Source: "shared_persistent", DedupKey: "included-hash", BaseScore: 0.8},
	}, OmittedItems: []ContextItem{{ID: "context:omitted", Source: "shared_persistent", BaseScore: 0.9}}}
	manifest := buildMemoryInjectionManifest(compiled, "run-1", "task-1", 1, "worker", "goal", policy)
	if manifest == nil || len(manifest.Items) != 1 || manifest.Items[0].ContextItemID != "included" || manifest.Items[0].ContentHash != "included-hash" {
		t.Fatalf("manifest = %+v", manifest)
	}
}

func TestMemoryEventsAndReportsRedactContentAndSecrets(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run", "session")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	payload, err := json.Marshal(map[string]any{
		"schema_version":  1,
		"context_item_id": "memory-1",
		"policy_version":  "v1",
		"content":         "do not persist this memory",
		"api_key":         "sk-secret-value-that-must-be-redacted",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(RunEvent{Type: "memory_retrieved", Actor: "runtime", IdempotencyKey: "memory:redaction", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(events[0].Payload)
	if strings.Contains(encoded, "sk-secret-value") || !strings.Contains(encoded, "[REDACTED]") {
		t.Fatalf("memory telemetry was not redacted: %s", encoded)
	}
	manifestPayload, err := json.Marshal(memoryEventPayload{SchemaVersion: 1, ContextItemID: "memory-1", PolicyVersion: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifestPayload), "content") {
		t.Fatalf("runtime memory payload exposes content field: %s", manifestPayload)
	}
}

func TestMemoryManifestSurvivesSessionReplay(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	es, err := NewEventStore(workspace, "run-1", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close()
	manifest := MemoryInjectionManifest{RetrievalID: "retrieval-1", RunID: "run-1", TaskID: "task-1", Attempt: 1, Agent: "worker", PolicyVersion: "v1", Items: []MemoryInjectionItem{{ContextItemID: "memory-1"}}}
	payload := []byte(`{"id":"task-1","status":"done","memory_manifests":[{"retrieval_id":"retrieval-1","run_id":"run-1","task_id":"task-1","attempt":1,"agent":"worker","policy_version":"v1","items":[{"context_item_id":"memory-1","source":"shared_persistent","rank":1,"base_score":0.5,"final_score":0.5,"score_parts":{"base_relevance":0.5}}],"fingerprint":"fp","created_at":"2026-01-01T00:00:00Z"}]}`)
	if err := es.Append(RunEvent{Type: "task_completed", TaskID: "task-1", Actor: "worker", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	events, _ := es.ReadEvents()
	tasks := ReduceToTodoList(events)
	if len(tasks) != 1 || len(tasks[0].MemoryManifests) != 1 || tasks[0].MemoryManifests[0].RetrievalID != manifest.RetrievalID {
		t.Fatalf("replayed tasks = %+v", tasks)
	}
}

func TestMemoryLearningReportCountsOnlyMemoryEventsAcrossRuns(t *testing.T) {
	t.Parallel()
	store, err := NewEventStore(t.TempDir(), "run-a", "session-memory-report")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	appendEvent := func(runID, eventType, payload string) {
		t.Helper()
		if err := store.Append(RunEvent{RunID: runID, Type: eventType, Actor: "test", Payload: []byte(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("run-a", "memory_retrieved", `{"retrieval_id":"retrieval-1"}`)
	appendEvent("run-b", "memory_retrieved", `{"retrieval_id":"retrieval-1"}`)
	appendEvent("run-b", "memory_retrieved", `true`)
	appendEvent("run-b", "memory_usage_recorded", `{"disposition":"applied"}`)
	appendEvent("run-a", "memory_usage_recorded", `{"disposition":"consulted"}`)
	appendEvent("run-b", "memory_usage_recorded", `true`)
	appendEvent("run-a", "memory_outcome_recorded", `true`)
	appendEvent("run-a", "task_progress", `{"retrieval_id":"noise","disposition":"applied"}`)
	for range 20 {
		appendEvent("run-b", "task_progress", `{"noise":true}`)
	}

	policy := agent.DefaultMemoryLearningPolicy()
	policy.Mode = agent.MemoryLearningObserve
	policy.PolicyVersion = "test-policy"
	c := &Coordinator{
		eventStore: store,
		session:    &TeamSession{Config: agent.TeamConfig{MemoryLearning: policy}},
		sessionData: &SessionData{LearningGaps: []LearningGap{
			{EventType: "memory_retrieved", IdempotencyKey: "memory:retrieved:key", PendingRepair: true, RepairEvent: &RunEvent{Type: "memory_retrieved"}},
			{ManualReviewRequired: true}, {PendingRepair: false},
			{EventType: "memory_outcome_recorded", PendingRepair: true}, // legacy unreplayable credit gap
			{EventType: "shared_working_memory_saved", PendingRepair: true},
		}},
	}
	want := MemoryLearningReport{
		Mode: agent.MemoryLearningObserve, PolicyVersion: "test-policy",
		RetrievalCount: 1, ExposureCount: 3, AppliedCount: 1, OutcomeCount: 1, PendingRepairGaps: 1, ManualReviewGaps: 2, UnrepairableGaps: 1,
	}
	if got := c.MemoryLearningReport(); got != want {
		t.Fatalf("report = %+v, want %+v", got, want)
	}
	encoded, err := json.Marshal(c.MemoryLearningReport())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "event_counts_unavailable") {
		t.Fatalf("available report unexpectedly changed JSON shape: %s", encoded)
	}

	store.stateValid = false
	want.RetrievalCount, want.ExposureCount, want.AppliedCount, want.OutcomeCount = 0, 0, 0, 0
	want.EventCountsUnavailable = true
	if got := c.MemoryLearningReport(); got != want {
		t.Fatalf("invalid store report = %+v, want %+v", got, want)
	}
	encoded, err = json.Marshal(c.MemoryLearningReport())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"event_counts_unavailable":true`) {
		t.Fatalf("invalid store report lacks availability marker: %s", encoded)
	}

	c.eventStore = nil
	if got := c.MemoryLearningReport(); got != want {
		t.Fatalf("missing store report = %+v, want %+v", got, want)
	}
}

func TestUnknownMemoryIDFailsClosed(t *testing.T) {
	t.Parallel()
	c, manifest := memoryValidationCoordinator(t)
	result := &TaskResult{TaskID: manifest.TaskID, Attempt: 1, Source: "submitted", MemoryUses: []MemoryUseRef{{RetrievalID: manifest.RetrievalID, ContextItemID: "forged", Disposition: MemoryUseApplied, Confidence: 1}}}
	if err := c.validateMemoryUseClaims(context.Background(), manifest.TaskID, result); err == nil || !strings.Contains(err.Error(), "was not injected") {
		t.Fatalf("validation error = %v", err)
	}
}

func TestMemoryUseSealsRuntimeAttempt(t *testing.T) {
	t.Parallel()
	c, manifest := memoryValidationCoordinator(t)
	result := &TaskResult{TaskID: manifest.TaskID, Source: "submitted", MemoryUses: []MemoryUseRef{{RetrievalID: manifest.RetrievalID, ContextItemID: "memory-1", Disposition: MemoryUseApplied, Confidence: 1}}}
	if err := c.validateMemoryUseClaims(context.Background(), manifest.TaskID, result); err != nil {
		t.Fatal(err)
	}
	if result.Attempt != manifest.Attempt {
		t.Fatalf("sealed attempt = %d, want %d", result.Attempt, manifest.Attempt)
	}
}

func TestMemoryUseReasonCodeCannotCarryProseOrSecrets(t *testing.T) {
	t.Parallel()
	c, manifest := memoryValidationCoordinator(t)
	result := &TaskResult{TaskID: manifest.TaskID, Source: "submitted", MemoryUses: []MemoryUseRef{{RetrievalID: manifest.RetrievalID, ContextItemID: "memory-1", Disposition: MemoryUseRejected, ReasonCode: "the full prompt said sk-secret", Confidence: 1}}}
	if err := c.validateMemoryUseClaims(context.Background(), manifest.TaskID, result); err == nil {
		t.Fatal("free-form reason_code was accepted into memory telemetry")
	}
}

func TestMemoryUseCannotCrossTaskOrAttempt(t *testing.T) {
	t.Parallel()
	c, manifest := memoryValidationCoordinator(t)
	result := &TaskResult{TaskID: manifest.TaskID, Attempt: 2, Source: "submitted", MemoryUses: []MemoryUseRef{{RetrievalID: manifest.RetrievalID, ContextItemID: "memory-1", Disposition: MemoryUseApplied, Confidence: 1}}}
	if err := c.validateMemoryUseClaims(context.Background(), manifest.TaskID, result); err == nil {
		t.Fatal("cross-attempt memory claim was accepted")
	}
}

func TestMemoryUseRejectsRevisionChangedAfterInjection(t *testing.T) {
	t.Parallel()
	c, manifest := memoryValidationCoordinator(t)
	manifest.Items[0].ContentHash = "different-revision"
	if err := c.taskTracker.TodoList().SetMemoryManifest(manifest.TaskID, &manifest); err != nil {
		t.Fatal(err)
	}
	result := &TaskResult{TaskID: manifest.TaskID, Attempt: manifest.Attempt, Source: "submitted", MemoryUses: []MemoryUseRef{{RetrievalID: manifest.RetrievalID, ContextItemID: "memory-1", Disposition: MemoryUseApplied, Confidence: 1}}}
	if err := c.validateMemoryUseClaims(t.Context(), manifest.TaskID, result); err == nil || !strings.Contains(err.Error(), "revision changed") {
		t.Fatalf("revision mismatch error = %v", err)
	}
}

func TestFreeTextResultCannotClaimAppliedMemory(t *testing.T) {
	t.Parallel()
	c, manifest := memoryValidationCoordinator(t)
	result := ParseFreeTextResult("done")
	result.MemoryUses = []MemoryUseRef{{RetrievalID: manifest.RetrievalID, ContextItemID: "memory-1", Disposition: MemoryUseApplied, Confidence: 1}}
	if err := c.validateMemoryUseClaims(context.Background(), manifest.TaskID, result); err == nil {
		t.Fatal("free-text memory claim was accepted")
	}
}

func memoryValidationCoordinator(t *testing.T) (*Coordinator, MemoryInjectionManifest) {
	t.Helper()
	repo, err := contextstore.OpenSQLiteInMemory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if err := repo.Append(context.Background(), contextstore.ContextItem{ID: "memory-1", Kind: contextstore.ContextPattern, Content: "procedure", Scope: contextstore.Scope{ProjectID: "project"}, Lifecycle: contextstore.LifecycleConfirmed}); err != nil {
		t.Fatal(err)
	}
	tracker := NewTaskTracker()
	tasks := tracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "task"}})
	stored, err := repo.Get(context.Background(), "memory-1")
	if err != nil {
		t.Fatal(err)
	}
	manifest := MemoryInjectionManifest{RetrievalID: "retrieval-1", RunID: "run-1", TaskID: tasks[0].ID, Attempt: 1, Agent: "worker", PolicyVersion: "v1", Items: []MemoryInjectionItem{{ContextItemID: "memory-1", ContentHash: stored.ContentHash}}}
	if err := tracker.TodoList().SetMemoryManifest(tasks[0].ID, &manifest); err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{contextRepo: repo, taskTracker: tracker, executionRunID: "run-1", taskAttempts: map[string]int{tasks[0].ID: 1}}
	return c, manifest
}

func TestDirectResultChecksLiveMemoryBeforeOtherClaims(t *testing.T) {
	c, manifest := memoryValidationCoordinator(t)
	c.session = &TeamSession{Config: agent.TeamConfig{MemoryLearning: agent.MemoryLearningPolicy{Mode: agent.MemoryLearningObserve}}}
	tool := &submitResultTool{coordinator: c, todoID: manifest.TaskID}
	for _, tc := range []struct {
		item string
		want RepairFailureReason
	}{{"memory-1", RepairFailureInvalidSchema}, {"unknown-memory", RepairFailureSource}} {
		raw := fmt.Sprintf(`{"status":"success","summary":["malformed"],"memory_uses":[{"retrieval_id":%q,"context_item_id":%q,"disposition":"APPLIED","confidence":1}]}`, manifest.RetrievalID, tc.item)
		resp, err := tool.Run(t.Context(), fantasy.ToolCall{Name: submitResultToolName, Input: raw})
		if err != nil || submissionFailureMetadata(resp.Metadata) != tc.want {
			t.Fatalf("memory %s rejected as %s, %v, want %s", tc.item, resp.Metadata, err, tc.want)
		}
	}
}

func TestNormalizerChecksLegacyMemoryClaimsBeforeAction(t *testing.T) {
	fixture, manifest := memoryValidationCoordinator(t)
	calls := 0
	c, _, item := newDirectNormalizationRun(t, func(ctx context.Context, draft []byte) ([]byte, error) {
		calls++
		return echoNormalization(ctx, draft)
	}, nil)
	c.contextRepo = fixture.contextRepo
	c.session.Config.MemoryLearning.Mode = agent.MemoryLearningObserve
	manifest.TaskID, manifest.RunID, manifest.Agent = item.ID, c.executionRunID, item.Agent
	if err := c.taskTracker.TodoList().SetMemoryManifest(item.ID, &manifest); err != nil {
		t.Fatal(err)
	}
	ctx := occurrenceTestContext(c, item.ID, manifest.Attempt)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	for _, tc := range []struct {
		field, use string
		want       RepairFailureReason
	}{
		{"Memory_Uses", `"context_item_id":"unknown-memory","disposition":"applied","confidence":1`, RepairFailureSource},
		{"memory_uses", `"Context_Item_Id":"unknown-memory","disposition":"applied","confidence":1`, RepairFailureSource},
		{"memory_uses", `"context_item_id":"unknown-memory","unknown":true`, RepairFailureSource},
		{"memory_uses", `"context_item_id":"memory-1","context_item_id":"unknown-memory","disposition":"invalid"`, RepairFailureSource},
		{"memory_uses", `"retrieval_id":"forged-retrieval","context_item_id":"memory-1","confidence":"invalid"`, RepairFailureSource},
		{"memory_uses", `"context_item_id":"memory-1","disposition":"invalid","confidence":1`, RepairFailureInvalidSchema},
		{"memory_uses", `"context_item_id":"memory-1","disposition":"applied","confidence":2`, RepairFailureInvalidSchema},
		{"Memory_Uses", `"Context_Item_Id":"memory-1","disposition":"applied","confidence":1`, ""},
	} {
		wire := fmt.Sprintf(`{"status":"success","summary":"done",%q:[{"retrieval_id":%q,%s}],"structured_payload":%s}`,
			tc.field, manifest.RetrievalID, tc.use, approvedNormalizationDraft)
		response, err := tool.Run(ctx, toolCallForTest(wire))
		if tc.want != "" {
			if err != nil || !response.IsError || submissionFailureMetadata(response.Metadata) != tc.want || calls != 0 {
				t.Fatalf("memory %s rejected as %s, want %s, calls=%d response=%+v err=%v", tc.use, response.Metadata, tc.want, calls, response, err)
			}
			continue
		}
		result := c.GetTaskResult(item.ID)
		if err != nil || response.IsError || calls != 1 || result == nil || len(result.MemoryUses) != 1 || result.MemoryUses[0].ContextItemID != manifest.Items[0].ContextItemID {
			t.Fatalf("bound memory claim was not settled: calls=%d result=%+v response=%+v err=%v", calls, result, response, err)
		}
	}
}

func TestRuleRevisionMemoryLearningEnforcesEffectiveVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	workspace := t.TempDir()
	repo, err := contextstore.OpenSQLite(filepath.Join(workspace, "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	scope := contextstore.Scope{ProjectID: "proj-mem", TeamID: "demo"}
	control := contextstore.ContextItem{
		ID:        "ltm-control",
		Kind:      contextstore.ContextPattern,
		Content:   "confirmed persistent procedure",
		Scope:     scope,
		Lifecycle: contextstore.LifecycleConfirmed,
		Metadata:  map[string]string{"memory_lifetime": "persistent"},
	}
	if err := repo.Append(ctx, control); err != nil {
		t.Fatal(err)
	}
	storedControl, err := repo.Get(ctx, control.ID)
	if err != nil {
		t.Fatal(err)
	}
	pendingRev, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey: "rule.pending",
		Kind:    contextstore.ContextConvention,
		Content: "pending rule draft",
		Scope:   scope,
		Source:  contextstore.SourceRef{Type: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewedAt := time.Now().UTC()
	supersededRev, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:              "rule.pending",
		SupersedesRevisionID: pendingRev.RevisionID,
		Kind:                 contextstore.ContextConvention,
		Content:              "superseded approved rule draft",
		Scope:                scope,
		Source:               contextstore.SourceRef{Type: "review"},
		ReviewStatus:         contextstore.RuleReviewApproved,
		ReviewedBy:           "maintainer",
		ReviewedAt:           &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewedAt2 := reviewedAt.Add(time.Minute)
	effectiveRev, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:              "rule.pending",
		SupersedesRevisionID: supersededRev.RevisionID,
		Kind:                 contextstore.ContextConvention,
		Content:              "current effective approved rule",
		Scope:                scope,
		Source:               contextstore.SourceRef{Type: "review"},
		ReviewStatus:         contextstore.RuleReviewApproved,
		ReviewedBy:           "maintainer",
		ReviewedAt:           &reviewedAt2,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	newCoordinator := func(live bool) (*Coordinator, MemoryInjectionManifest) {
		tracker := NewTaskTracker()
		tasks := tracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "task"}})
		manifest := MemoryInjectionManifest{
			RetrievalID:   "retrieval-1",
			RunID:         "run-1",
			TaskID:        tasks[0].ID,
			Attempt:       1,
			Agent:         "worker",
			PolicyVersion: "v1",
			Items: []MemoryInjectionItem{
				{ContextItemID: storedControl.ID, ContentHash: storedControl.ContentHash},
				{ContextItemID: pendingRev.RevisionID, ContentHash: pendingRev.ContentHash},
				{ContextItemID: supersededRev.RevisionID, ContentHash: supersededRev.ContentHash},
				{ContextItemID: effectiveRev.RevisionID, ContentHash: effectiveRev.ContentHash},
			},
		}
		if err := tracker.TodoList().SetMemoryManifest(tasks[0].ID, &manifest); err != nil {
			t.Fatal(err)
		}
		c := &Coordinator{
			taskTracker:    tracker,
			executionRunID: "run-1",
			taskAttempts:   map[string]int{tasks[0].ID: 1},
			session: &TeamSession{
				Workspace: workspace,
				Scope:     WorkspaceScope{ContextScopeID: scope.ProjectID},
				Config:    agent.TeamConfig{Name: scope.TeamID, MemoryLearning: agent.MemoryLearningPolicy{Mode: agent.MemoryLearningObserve}},
				Agents:    map[string]*agent.AgentDef{"worker": {Name: "worker"}},
			},
		}
		if live {
			c.contextRepo = repo
		}
		return c, manifest
	}

	for _, mode := range []struct {
		name string
		live bool
	}{
		{name: "live GetMany", live: true},
		{name: "recovery read-only Query", live: false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			c, manifest := newCoordinator(mode.live)
			allowed := memoryUseManifestItems(&manifest)

			check := func(id string, wantErr bool, substr string) {
				t.Helper()
				var err error
				if mode.live {
					result := &TaskResult{
						TaskID:     manifest.TaskID,
						Attempt:    1,
						Source:     "submitted",
						MemoryUses: []MemoryUseRef{{RetrievalID: manifest.RetrievalID, ContextItemID: id, Disposition: MemoryUseApplied, Confidence: 1}},
					}
					err = c.validateMemoryUseClaims(ctx, manifest.TaskID, result)
				} else {
					err = c.validateMemoryUseRecords(ctx, manifest.Agent, []string{id}, allowed)
				}
				if wantErr {
					if err == nil {
						t.Fatalf("id %q was unexpectedly accepted for attribution", id)
					}
					if substr != "" && !strings.Contains(err.Error(), substr) {
						t.Fatalf("id %q err = %v, want substring %q", id, err, substr)
					}
					return
				}
				if err != nil {
					t.Fatalf("valid id %q failed attribution: %v", id, err)
				}
			}

			for _, revID := range []string{pendingRev.RevisionID, supersededRev.RevisionID} {
				check(revID, true, "")
			}

			// Effective approved revision succeeds with matching hash.
			check(effectiveRev.RevisionID, false, "")

			// Mismatched hash on the valid control item must also fail closed.
			badHashManifest := manifest
			badHashManifest.Items = []MemoryInjectionItem{{ContextItemID: storedControl.ID, ContentHash: "mismatched-hash"}}
			if err := c.taskTracker.TodoList().SetMemoryManifest(manifest.TaskID, &badHashManifest); err != nil {
				t.Fatal(err)
			}
			allowed = memoryUseManifestItems(&badHashManifest)
			check(storedControl.ID, true, "revision changed")

			// Valid confirmed control succeeds.
			if err := c.taskTracker.TodoList().SetMemoryManifest(manifest.TaskID, &manifest); err != nil {
				t.Fatal(err)
			}
			allowed = memoryUseManifestItems(&manifest)
			check(storedControl.ID, false, "")
		})
	}
}
