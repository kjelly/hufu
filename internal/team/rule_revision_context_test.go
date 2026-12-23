package team

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/semantic"
)

func TestNewInvocationContextExcludesSupersededAndUnreviewedRules(t *testing.T) {
	baseTime := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	ctx := contextstore.WithEvaluationTime(context.Background(), baseTime)

	workspace := t.TempDir()
	dbPath := filepath.Join(workspace, "context.sqlite")
	repo, err := contextstore.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	scope := contextstore.Scope{ProjectID: "project", TeamID: "team"}
	otherScope := contextstore.Scope{ProjectID: "other-project", TeamID: "team"}
	control := contextstore.ContextItem{
		ID:        "control-lint",
		Kind:      contextstore.ContextConvention,
		Content:   "Enforce lint checks and receipt verification on every run",
		Scope:     scope,
		Lifecycle: contextstore.LifecycleConfirmed,
		Metadata:  map[string]string{"memory_lifetime": "persistent"},
	}
	if err := repo.Append(ctx, control); err != nil {
		t.Fatal(err)
	}

	reviewedAt1 := baseTime.Add(-2 * time.Hour)
	rev1, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:      "rule.python-tests",
		Kind:         contextstore.ContextConvention,
		Content:      "收據 verification rule: run tests with pytest before commit",
		Scope:        scope,
		Source:       contextstore.SourceRef{Type: "review", Ref: "pr-101"},
		Evidence:     []contextstore.EvidenceRef{{ItemID: control.ID, Type: "memory", Ref: "ev-101"}},
		ReviewStatus: contextstore.RuleReviewApproved,
		ReviewedBy:   "maintainer",
		ReviewedAt:   &reviewedAt1,
	})
	if err != nil {
		t.Fatal(err)
	}

	newCoord := func(runID string, rt *SemanticRetrievalRuntime, fake *conceptOllama) (*Coordinator, *SemanticRetrievalRuntime) {
		c := newTestCoordinator(t,
			withCoordinatorWorkspace(workspace),
			withTeamConfig(func(cfg *agent.TeamConfig) {
				cfg.Name = scope.TeamID
				cfg.MemoryLearning = agent.DefaultMemoryLearningPolicy()
				cfg.MemoryLearning.Mode = agent.MemoryLearningObserve
			}),
		)
		c.session.Scope.ContextScopeID = scope.ProjectID
		c.contextRepo = repo
		c.executionRunID = runID
		c.memoryRankingPolicy = MemoryRuntimeRankingPolicy{CandidateTopK: 10, InjectTopK: 5, MinimumRelevance: 0}
		if rt == nil {
			rt = attachSemanticRuntime(t, c, repo, fake, semantic.ModeActive)
			t.Cleanup(rt.Close)
		} else {
			hasher, sink, err := c.semanticTraceOptions()
			if err != nil {
				t.Fatal(err)
			}
			c.semanticRuntime = rt
			c.semanticTraceHasher, c.semanticTraceSink = hasher, sink
		}
		return c, rt
	}

	fake := newConceptOllama(t)

	// Invocation 1 sees rev1 (pytest) and control via FTS + semantic retrieval.
	c1, rt1 := newCoord("run-1", nil, fake)
	req1 := semanticRouteRequest("receipt duplicate verification and lint checks")
	route1, err := c1.contextRouter().Route(ctx, req1)
	if err != nil {
		t.Fatalf("invocation 1 route: %v", err)
	}
	inv1Compiled, err := c1.ContextCompiler().CompileCoordinatorContext(ctx, CoordinatorContextInput{
		Request:         req1,
		Goal:            req1.Goal,
		ModelContext:    ModelContextSpec{ContextWindow: 32000},
		CanonicalMemory: &route1.Bundle,
	})
	if err != nil {
		t.Fatalf("invocation 1 compile: %v", err)
	}
	inv1ContextManifest, err := BuildContextInjectionManifest(req1, inv1Compiled, route1.Decisions, "coordinator", baseTime, c1.session.Config.MemoryLearning)
	if err != nil {
		t.Fatalf("invocation 1 context manifest: %v", err)
	}
	inv1MemoryManifest := buildMemoryInjectionManifestFromContextManifest(inv1Compiled, &inv1ContextManifest, "run-1", "task-1", 1, "coordinator", req1.Goal, c1.session.Config.MemoryLearning)
	inv1Prompt := inv1Compiled.Prompt
	if !strings.Contains(inv1Prompt, "pytest") || !strings.Contains(inv1Prompt, control.Content) {
		t.Fatalf("invocation 1 prompt missing rev1 or control:\n%s", inv1Prompt)
	}
	if !manifestHasContextID(inv1MemoryManifest, rev1.RevisionID) {
		t.Fatalf("invocation 1 memory manifest missing rev1 %s: %+v", rev1.RevisionID, inv1MemoryManifest.Items)
	}

	// Revise pytest -> unittest (rev2 approved), add unreviewed pending rule,
	// and add a cross-project approved rule with the same RuleKey.
	reviewedAt2 := baseTime.Add(-30 * time.Minute)
	rev2, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:              "rule.python-tests",
		SupersedesRevisionID: rev1.RevisionID,
		Kind:                 contextstore.ContextConvention,
		Content:              "收據 verification rule: run tests with unittest before commit",
		Scope:                scope,
		Source:               contextstore.SourceRef{Type: "review", Ref: "pr-202"},
		Evidence:             []contextstore.EvidenceRef{{ItemID: control.ID, Type: "memory", Ref: "ev-202"}},
		ReviewStatus:         contextstore.RuleReviewApproved,
		ReviewedBy:           "maintainer",
		ReviewedAt:           &reviewedAt2,
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:              "rule.python-tests",
		SupersedesRevisionID: rev2.RevisionID,
		Kind:                 contextstore.ContextConvention,
		Content:              "收據 verification rule: run tests with nose_pending_only",
		Scope:                scope,
		Source:               contextstore.SourceRef{Type: "manual", Ref: "draft-303"},
	})
	if err != nil {
		t.Fatal(err)
	}
	otherRev, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:      "rule.python-tests",
		Kind:         contextstore.ContextConvention,
		Content:      "收據 verification rule: run tests with pytest_other_project",
		Scope:        otherScope,
		Source:       contextstore.SourceRef{Type: "review", Ref: "pr-other"},
		ReviewStatus: contextstore.RuleReviewApproved,
		ReviewedBy:   "other-maintainer",
		ReviewedAt:   &reviewedAt2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Invocation 2 BEFORE semantic refresh (index lag): reuse rt1 whose active
	// generation still holds rev1's vector, so hybrid/semantic/FTS must exclude rev1.
	c2Lag, _ := newCoord("run-2-lag", rt1, fake)
	req2Lag := semanticRouteRequest("receipt pytest verification lint")
	route2Lag, err := c2Lag.contextRouter().Route(ctx, req2Lag)
	if err != nil {
		t.Fatalf("invocation 2 (lag) route: %v", err)
	}
	lagIDs := bundlePersistentIDs(route2Lag.Bundle)
	for _, forbidden := range []string{rev1.RevisionID, pending.RevisionID, otherRev.RevisionID} {
		if slices.Contains(lagIDs, forbidden) {
			t.Fatalf("invocation 2 (lag) leaked forbidden rule %s: %v", forbidden, lagIDs)
		}
	}
	if !slices.Contains(lagIDs, rev2.RevisionID) || !slices.Contains(lagIDs, control.ID) {
		t.Fatalf("invocation 2 (lag) missing rev2 or control: %v", lagIDs)
	}

	// Invocation 2 AFTER semantic + FTS rebuild: compile full prompt and check
	// actual compiled context, FTS, semantic, and merged results.
	if err := repo.RebuildLexical(ctx); err != nil {
		t.Fatal(err)
	}
	c2, rt2 := newCoord("run-2", nil, fake)
	if _, err := rt2.RefreshNow(ctx); err != nil {
		t.Fatalf("semantic refresh: %v", err)
	}
	req2 := semanticRouteRequest("receipt duplicate verification and lint checks")
	route2, err := c2.contextRouter().Route(ctx, req2)
	if err != nil {
		t.Fatalf("invocation 2 route: %v", err)
	}
	ids2 := bundlePersistentIDs(route2.Bundle)
	for _, forbidden := range []string{rev1.RevisionID, pending.RevisionID, otherRev.RevisionID} {
		if slices.Contains(ids2, forbidden) {
			t.Fatalf("invocation 2 leaked forbidden rule %s: %v", forbidden, ids2)
		}
	}
	if !slices.Contains(ids2, rev2.RevisionID) || !slices.Contains(ids2, control.ID) {
		t.Fatalf("invocation 2 missing rev2 or control: %v", ids2)
	}
	inv2Compiled, err := c2.ContextCompiler().CompileCoordinatorContext(ctx, CoordinatorContextInput{
		Request:         req2,
		Goal:            req2.Goal,
		ModelContext:    ModelContextSpec{ContextWindow: 32000},
		CanonicalMemory: &route2.Bundle,
	})
	if err != nil {
		t.Fatalf("invocation 2 compile: %v", err)
	}
	if strings.Contains(inv2Compiled.Prompt, "pytest") ||
		strings.Contains(inv2Compiled.Prompt, "nose_pending_only") ||
		strings.Contains(inv2Compiled.Prompt, "pytest_other_project") {
		t.Fatalf("invocation 2 compiled prompt leaked invalid rule:\n%s", inv2Compiled.Prompt)
	}
	if !strings.Contains(inv2Compiled.Prompt, "unittest") || !strings.Contains(inv2Compiled.Prompt, control.Content) {
		t.Fatalf("invocation 2 compiled prompt missing rev2 or control:\n%s", inv2Compiled.Prompt)
	}

	// Invocation 1's snapshot and manifests stay unchanged, and historical
	// replay still returns rev1's original evidence without overwrite.
	if inv1Compiled.Prompt != inv1Prompt || !manifestHasContextID(inv1MemoryManifest, rev1.RevisionID) {
		t.Fatal("invocation 1 compiled snapshot or manifest was mutated by invocation 2")
	}
	ro, err := contextstore.OpenSQLiteReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	replayed, err := ro.GetRuleRevisionScoped(ctx, rev1.RevisionID, contextstore.ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil {
		t.Fatalf("replay rev1: %v", err)
	}
	if replayed.Content != rev1.Content || replayed.ContentHash != rev1.ContentHash || replayed.Source != rev1.Source || !slices.Equal(replayed.Evidence, rev1.Evidence) {
		t.Fatalf("replayed rev1 mismatch: got %+v, want %+v", replayed, rev1)
	}
	history, err := ro.ListRuleRevisions(ctx, "rule.python-tests", contextstore.RuleRevisionHistoryOptions{Scope: scope, IncludeContent: true})
	if err != nil || len(history) != 3 || history[0].RevisionID != rev1.RevisionID || history[1].RevisionID != rev2.RevisionID || history[2].RevisionID != pending.RevisionID {
		t.Fatalf("replayed history mismatch: %+v err=%v", history, err)
	}
}

func bundlePersistentIDs(bundle CanonicalContextBundle) []string {
	ids := make([]string, 0, len(bundle.SharedPersistent))
	for _, item := range bundle.SharedPersistent {
		ids = append(ids, item.ID)
	}
	return ids
}

func manifestHasContextID(manifest *MemoryInjectionManifest, id string) bool {
	if manifest == nil {
		return false
	}
	for _, item := range manifest.Items {
		if item.ContextItemID == id {
			return true
		}
	}
	return false
}
