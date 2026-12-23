package context

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRuleRevisionsEffectiveVersionAcrossReadsAndConfirmation(t *testing.T) {
	baseTime := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	ctx := WithEvaluationTime(context.Background(), baseTime)
	dbPath := filepath.Join(t.TempDir(), "context.sqlite")
	repo, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	scope := Scope{ProjectID: "proj-eff", TeamID: "team-a"}
	otherScope := Scope{ProjectID: "proj-other", TeamID: "team-a"}
	control := ContextItem{
		ID:        "ctx-control",
		Kind:      ContextConvention,
		Content:   "Always keep test fixtures deterministic in repo",
		Scope:     scope,
		Lifecycle: LifecycleConfirmed,
		Metadata:  map[string]string{"memory_lifetime": "persistent"},
	}
	if err := repo.Append(ctx, control); err != nil {
		t.Fatal(err)
	}

	pendingInit, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.test-runner",
		Kind:    ContextConvention,
		Content: "Run tests with pytest_pending_only",
		Scope:   scope,
		Source:  SourceRef{Type: "manual", Ref: "draft-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewedAt1 := baseTime.Add(-2 * time.Hour)
	rev1, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.test-runner",
		SupersedesRevisionID: pendingInit.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Run tests with pytest before commit",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "pr-1"},
		Evidence:             []EvidenceRef{{ItemID: control.ID, Type: "memory", Ref: "ev-1"}},
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           "reviewer",
		ReviewedAt:           &reviewedAt1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Cross-project rule with the same RuleKey must stay isolated.
	otherReviewedAt := baseTime.Add(-time.Hour)
	otherRev, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:      "rule.test-runner",
		Kind:         ContextConvention,
		Content:      "Run tests with pytest_other_project",
		Scope:        otherScope,
		Source:       SourceRef{Type: "review", Ref: "pr-other"},
		ReviewStatus: RuleReviewApproved,
		ReviewedBy:   "reviewer-b",
		ReviewedAt:   &otherReviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build semantic projections (retrievable-v1 and project-all-v0) while rev1 is active.
	embedder := newHashEmbedder()
	builderRetrievable, err := NewSemanticBuilder(repo, embedder, SemanticBuilderOptions{InventoryPolicy: InventoryPolicyRetrievable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := builderRetrievable.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	semRetrievable, err := NewSemanticIndexWithOptions(repo, repo, embedder, SemanticIndexOptions{InventoryPolicy: InventoryPolicyRetrievable})
	if err != nil {
		t.Fatal(err)
	}
	builderAll, err := NewSemanticBuilder(repo, embedder, SemanticBuilderOptions{InventoryPolicy: InventoryPolicyProjectAll})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := builderAll.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	semAll, err := NewSemanticIndexWithOptions(repo, repo, embedder, SemanticIndexOptions{InventoryPolicy: InventoryPolicyProjectAll})
	if err != nil {
		t.Fatal(err)
	}

	// Pending revision stays invisible and refuses generic lifecycle mutations.
	if _, err := repo.Get(ctx, pendingInit.RevisionID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Get(pendingInit) err = %v, want sql.ErrNoRows", err)
	}
	if err := repo.ConfirmCandidates(ctx, []string{pendingInit.RevisionID}, CandidateBinding{Evidence: EvidenceRef{Type: "receipt", Ref: "r1"}}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ConfirmCandidates(pendingInit) err = %v, want sql.ErrNoRows", err)
	}
	// Approved revision refuses generic confirm/bind/lifecycle/retire mutations.
	if err := repo.ConfirmCandidates(ctx, []string{rev1.RevisionID}, CandidateBinding{Evidence: EvidenceRef{Type: "receipt", Ref: "r1"}}); !errors.Is(err, ErrReservedSourceType) {
		t.Fatalf("ConfirmCandidates(rev1) err = %v, want ErrReservedSourceType", err)
	}
	if err := repo.BindCandidates(ctx, []string{rev1.RevisionID}, CandidateBinding{Evidence: EvidenceRef{Type: "receipt", Ref: "r1"}}); !errors.Is(err, ErrReservedSourceType) {
		t.Fatalf("BindCandidates(rev1) err = %v, want ErrReservedSourceType", err)
	}
	if err := repo.UpdateLifecycle(ctx, []string{rev1.RevisionID}, LifecycleRejected); !errors.Is(err, ErrReservedSourceType) {
		t.Fatalf("UpdateLifecycle(rev1) err = %v, want ErrReservedSourceType", err)
	}
	if err := repo.RetireConfirmed(ctx, []string{rev1.RevisionID}, "manual retire"); !errors.Is(err, ErrReservedSourceType) {
		t.Fatalf("RetireConfirmed(rev1) err = %v, want ErrReservedSourceType", err)
	}

	// Revise rule.test-runner: pytest -> unittest (approved rev2).
	reviewedAt2 := baseTime.Add(-30 * time.Minute)
	rev2, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.test-runner",
		SupersedesRevisionID: rev1.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Run tests with unittest before commit",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "pr-2"},
		Evidence:             []EvidenceRef{{ItemID: control.ID, Type: "memory", Ref: "ev-2"}},
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           "reviewer",
		ReviewedAt:           &reviewedAt2,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Pending and rejected successors on top of rev2 must NOT activate or displace rev2.
	pendingTail, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.test-runner",
		SupersedesRevisionID: rev2.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Run tests with nose_pending_only",
		Scope:                scope,
		Source:               SourceRef{Type: "manual", Ref: "draft-3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rejectedAt := baseTime.Add(-10 * time.Minute)
	rejectedTail, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.test-runner",
		SupersedesRevisionID: pendingTail.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Run tests with nose_rejected_only",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "pr-reject"},
		ReviewStatus:         RuleReviewRejected,
		ReviewedBy:           "reviewer",
		ReviewedAt:           &rejectedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	eff, err := repo.EffectiveRuleRevision(ctx, "rule.test-runner", ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || eff.RevisionID != rev2.RevisionID || eff.Content != rev2.Content {
		t.Fatalf("EffectiveRuleRevision = %+v err=%v, want rev2", eff, err)
	}
	// Cross-project effective revision remains untouched.
	otherEff, err := repo.EffectiveRuleRevision(ctx, "rule.test-runner", ScopedReadOptions{Scope: otherScope, IncludeContent: true})
	if err != nil || otherEff.RevisionID != otherRev.RevisionID {
		t.Fatalf("other project EffectiveRuleRevision = %+v err=%v, want %s", otherEff, err, otherRev.RevisionID)
	}

	assertOnlyRev2AndControl := func(label string, ids []string) {
		t.Helper()
		for _, forbidden := range []string{pendingInit.RevisionID, rev1.RevisionID, pendingTail.RevisionID, rejectedTail.RevisionID, otherRev.RevisionID} {
			if slices.Contains(ids, forbidden) {
				t.Fatalf("%s leaked forbidden revision %s: got %v", label, forbidden, ids)
			}
		}
		if !slices.Contains(ids, rev2.RevisionID) || !slices.Contains(ids, control.ID) {
			t.Fatalf("%s missing rev2 or control: got %v", label, ids)
		}
	}

	// Simulate index lag: clear superseded_by on rev1 in raw SQLite and rebuild FTS.
	if _, err := repo.db.ExecContext(ctx, `UPDATE context_items SET superseded_by=NULL WHERE id=?`, rev1.RevisionID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RebuildLexical(ctx); err != nil {
		t.Fatal(err)
	}

	queried, err := repo.Query(ctx, RepositoryQuery{Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true})
	if err != nil {
		t.Fatal(err)
	}
	var qIDs []string
	for _, it := range queried {
		qIDs = append(qIDs, it.ID)
	}
	assertOnlyRev2AndControl("Query (lagged mirror)", qIDs)

	var iterIDs []string
	if err := repo.Iterate(ctx, RepositoryQuery{Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true}, func(it ContextItem) error {
		iterIDs = append(iterIDs, it.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertOnlyRev2AndControl("Iterate (lagged mirror)", iterIDs)

	proj, err := repo.QuerySharedPersistentProjection(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	var projIDs []string
	for _, it := range proj {
		projIDs = append(projIDs, it.ID)
	}
	assertOnlyRev2AndControl("QuerySharedPersistentProjection (lagged mirror)", projIDs)

	// Exact and lexical queries for pytest/nose/other project must return empty.
	for _, badQuery := range []string{"pytest", "pytest_pending_only", "nose_pending_only", "nose_rejected_only", "pytest_other_project"} {
		exact, err := repo.SearchExact(ctx, SearchRequest{Query: badQuery, Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true})
		if err != nil || len(exact) != 0 {
			t.Fatalf("SearchExact(%q) leaked %+v err=%v", badQuery, exact, err)
		}
		lexical, err := repo.SearchLexical(ctx, SearchRequest{Query: badQuery, Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true})
		if err != nil || len(lexical) != 0 {
			t.Fatalf("SearchLexical(%q) leaked %+v err=%v", badQuery, lexical, err)
		}
	}
	lexOK, err := repo.SearchLexical(ctx, SearchRequest{Query: "unittest", Scope: scope, Visibility: VisibilitySubtree})
	if err != nil || len(lexOK) != 1 || lexOK[0].Item.ID != rev2.RevisionID {
		t.Fatalf("SearchLexical(unittest) = %+v err=%v, want rev2", lexOK, err)
	}

	// Lagging semantic index (still holding rev1's vector) must NOT return rev1.
	lagRes, _, err := HybridRetrieveWithOptions(ctx, repo, SearchRequest{
		Query: "Run tests with pytest", Scope: scope, Visibility: VisibilitySubtree, Limit: 10,
	}, HybridRetrievalOptions{Vector: semRetrievable, Mode: RetrievalActive})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(resultIDs(lagRes), rev1.RevisionID) {
		t.Fatalf("lagging hybrid retrieve leaked rev1: %v", resultIDs(lagRes))
	}

	// Rebuild both retrievable-v1 and project-all-v0 semantic indexes.
	if _, err := builderRetrievable.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := builderAll.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	for label, idx := range map[string]*SemanticIndex{
		"semantic retrievable-v1": semRetrievable,
		"semantic project-all-v0": semAll,
	} {
		vecRes, err := idx.SearchVector(ctx, SearchRequest{Query: "Run tests", Scope: scope, Visibility: VisibilitySubtree, Limit: 10})
		if err != nil {
			t.Fatalf("%s SearchVector err: %v", label, err)
		}
		assertOnlyRev2AndControl(label, resultIDs(vecRes))
		hybridRes, _, err := HybridRetrieveWithOptions(ctx, repo, SearchRequest{
			Query: "Run tests with pytest before commit", Scope: scope, Visibility: VisibilitySubtree, Limit: 10,
		}, HybridRetrievalOptions{Vector: idx, Mode: RetrievalActive})
		if err != nil {
			t.Fatalf("%s HybridRetrieve err: %v", label, err)
		}
		assertOnlyRev2AndControl(label+" hybrid", resultIDs(hybridRes))
	}

	// Validity window / expiry excludes effective revision without resurrecting rev1.
	validFromFuture := baseTime.Add(time.Hour)
	futureRev, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:      "rule.future",
		Kind:         ContextConvention,
		Content:      "Future rule effective later",
		Scope:        scope,
		Source:       SourceRef{Type: "review", Ref: "pr-future"},
		ValidFrom:    &validFromFuture,
		ReviewStatus: RuleReviewApproved,
		ReviewedBy:   "reviewer",
		ReviewedAt:   &reviewedAt2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.EffectiveRuleRevision(ctx, "rule.future", ScopedReadOptions{Scope: scope}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("future rule unexpectedly effective: err=%v", err)
	}
	if hits, err := repo.SearchLexical(ctx, SearchRequest{Query: "Future", Scope: scope, Visibility: VisibilitySubtree}); err != nil || len(hits) != 0 {
		t.Fatalf("future rule leaked in lexical search: %+v err=%v", hits, err)
	}
	// Once clock advances into its validity window, it becomes effective.
	futureCtx := WithEvaluationTime(context.Background(), validFromFuture)
	if got, err := repo.EffectiveRuleRevision(futureCtx, "rule.future", ScopedReadOptions{Scope: scope}); err != nil || got.RevisionID != futureRev.RevisionID {
		t.Fatalf("future rule at valid_from = %+v err=%v, want %s", got, err, futureRev.RevisionID)
	}
	// Expired rev2 does NOT resurrect rev1.
	pastExpiry := baseTime.Add(-time.Minute)
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.test-runner",
		SupersedesRevisionID: rejectedTail.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Run tests with expired_runner",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "pr-exp"},
		ExpiresAt:            &pastExpiry,
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           "reviewer",
		ReviewedAt:           &reviewedAt2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.EffectiveRuleRevision(ctx, "rule.test-runner", ScopedReadOptions{Scope: scope}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired chain should have no effective revision, err=%v", err)
	}
	if hits, err := repo.SearchLexical(ctx, SearchRequest{Query: "pytest", Scope: scope, Visibility: VisibilitySubtree}); err != nil || len(hits) != 0 {
		t.Fatalf("rev1 resurrected after rev3 expired: %+v err=%v", hits, err)
	}

	// Historical replay preserves rev1's original content, hash, source, and evidence.
	replayed, err := repo.Get(ctx, rev1.RevisionID)
	if err != nil || replayed.Content != rev1.Content || replayed.ContentHash != rev1.ContentHash {
		t.Fatalf("Get(rev1) after revisions = %+v err=%v", replayed, err)
	}
	ro, err := OpenSQLiteReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	revReplay, err := ro.GetRuleRevisionScoped(ctx, rev1.RevisionID, ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || revReplay.Content != rev1.Content || revReplay.ContentHash != rev1.ContentHash || revReplay.Source != rev1.Source || !slices.Equal(revReplay.Evidence, rev1.Evidence) {
		t.Fatalf("GetRuleRevisionScoped(rev1) mismatch: %+v err=%v", revReplay, err)
	}
	history, err := ro.ListRuleRevisions(ctx, "rule.test-runner", RuleRevisionHistoryOptions{Scope: scope, IncludeContent: true})
	if err != nil || len(history) != 6 {
		t.Fatalf("ListRuleRevisions len=%d err=%v, want 6", len(history), err)
	}
}

func TestRuleRevisionsRollbackReopenAndRebuildConsistency(t *testing.T) {
	baseTime := time.Date(2026, 4, 4, 15, 0, 0, 0, time.UTC)
	ctx := WithEvaluationTime(context.Background(), baseTime)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "context.sqlite")

	repo, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	scope := Scope{ProjectID: "proj-rollback", TeamID: "team-a"}
	evidenceItem := ContextItem{
		ID:        "ev-source-item",
		Kind:      ContextConvention,
		Content:   "Evidence backing verification baseline",
		Scope:     scope,
		Lifecycle: LifecycleConfirmed,
		Metadata:  map[string]string{"memory_lifetime": "persistent"},
	}
	if err := repo.Append(ctx, evidenceItem); err != nil {
		t.Fatal(err)
	}

	reviewedAtA := baseTime.Add(-2 * time.Hour)
	validFrom := baseTime.Add(-3 * time.Hour)
	validUntil := baseTime.Add(3 * time.Hour)
	revA, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:      "rule.runner",
		Kind:         ContextConvention,
		Content:      "Run verification with alpha_runner",
		Scope:        scope,
		Source:       SourceRef{Type: "review", Ref: "pr-a", Path: "docs/runner.md"},
		Evidence:     []EvidenceRef{{ItemID: evidenceItem.ID, Type: "memory", Ref: "ev-alpha"}},
		ValidFrom:    &validFrom,
		ValidUntil:   &validUntil,
		ReviewStatus: RuleReviewApproved,
		ReviewedBy:   "alice",
		ReviewedAt:   &reviewedAtA,
	})
	if err != nil {
		t.Fatal(err)
	}

	reviewedAtB := baseTime.Add(-time.Hour)
	revB, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.runner",
		SupersedesRevisionID: revA.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Run verification with beta_runner",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "pr-b"},
		Evidence:             []EvidenceRef{{ItemID: evidenceItem.ID, Type: "memory", Ref: "ev-beta"}},
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           "bob",
		ReviewedAt:           &reviewedAtB,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build semantic projections while revB is active so rollback exercises stale vectors.
	embedder := newHashEmbedder()
	builderRetrievable, err := NewSemanticBuilder(repo, embedder, SemanticBuilderOptions{InventoryPolicy: InventoryPolicyRetrievable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := builderRetrievable.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	builderAll, err := NewSemanticBuilder(repo, embedder, SemanticBuilderOptions{InventoryPolicy: InventoryPolicyProjectAll})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := builderAll.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	semRetrievable, err := NewSemanticIndexWithOptions(repo, repo, embedder, SemanticIndexOptions{InventoryPolicy: InventoryPolicyRetrievable})
	if err != nil {
		t.Fatal(err)
	}

	reviewedAtRollback := baseTime.Add(-10 * time.Minute)
	restoredA, err := repo.RollbackRuleRevision(ctx, RollbackRuleRevisionInput{
		RuleKey:                "rule.runner",
		Scope:                  scope,
		ExpectedHeadRevisionID: revB.RevisionID,
		TargetRevisionID:       revA.RevisionID,
		ReviewedBy:             "carol",
		ReviewedAt:             &reviewedAtRollback,
	})
	if err != nil {
		t.Fatal(err)
	}

	if restoredA.RevisionID == revA.RevisionID || restoredA.RevisionID == revB.RevisionID {
		t.Fatalf("restored revision reused old ID: %s", restoredA.RevisionID)
	}
	if restoredA.ContentHash != revA.ContentHash || restoredA.Content != revA.Content || restoredA.Kind != revA.Kind {
		t.Fatalf("restored content mismatch: got=%+v want=%+v", restoredA, revA)
	}
	if restoredA.SupersedesRevisionID != revB.RevisionID || restoredA.Ordinal != revB.Ordinal+1 {
		t.Fatalf("restored chain link mismatch: %+v", restoredA)
	}
	wantSource := SourceRef{Type: "rollback", Ref: revA.RevisionID, Path: revA.Source.Path}
	if restoredA.Source != wantSource {
		t.Fatalf("restored source = %+v, want %+v", restoredA.Source, wantSource)
	}
	if !slices.Equal(restoredA.Evidence, revA.Evidence) {
		t.Fatalf("restored evidence = %+v, want %+v", restoredA.Evidence, revA.Evidence)
	}
	if restoredA.ReviewedBy != "carol" || restoredA.ReviewedAt == nil || !restoredA.ReviewedAt.Equal(reviewedAtRollback) {
		t.Fatalf("restored review metadata mismatch: %+v", restoredA)
	}
	if restoredA.ValidFrom == nil || !restoredA.ValidFrom.Equal(validFrom) || restoredA.ValidUntil == nil || !restoredA.ValidUntil.Equal(validUntil) {
		t.Fatalf("restored validity mismatch: %+v", restoredA)
	}

	// Check effectiveness and stale vector exclusion before reopen/rebuild.
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{revA.RevisionID, false},
		{revB.RevisionID, false},
		{restoredA.RevisionID, true},
	} {
		isRule, effective, err := repo.CheckRuleRevisionEffective(ctx, tc.id)
		if err != nil || !isRule || effective != tc.want {
			t.Fatalf("CheckRuleRevisionEffective(%s) = (%v,%v,%v), want (true,%v,nil)", tc.id, isRule, effective, err, tc.want)
		}
	}
	lagRes, _, err := HybridRetrieveWithOptions(ctx, repo, SearchRequest{
		Query: "Run verification with beta_runner", Scope: scope, Visibility: VisibilitySubtree, Limit: 10,
	}, HybridRetrievalOptions{Vector: semRetrievable, Mode: RetrievalActive})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{revA.RevisionID, revB.RevisionID} {
		if slices.Contains(resultIDs(lagRes), forbidden) {
			t.Fatalf("lagging hybrid retrieve leaked %s: %v", forbidden, resultIDs(lagRes))
		}
	}

	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen read-only and verify durable history, provenance, evidence, and audit events.
	ro, err := OpenSQLiteReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	effRO, err := ro.EffectiveRuleRevision(ctx, "rule.runner", ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || effRO.RevisionID != restoredA.RevisionID || effRO.ContentHash != revA.ContentHash {
		t.Fatalf("ro EffectiveRuleRevision = %+v err=%v, want %s", effRO, err, restoredA.RevisionID)
	}
	headRO, err := ro.HeadRuleRevision(ctx, "rule.runner", ScopedReadOptions{Scope: scope})
	if err != nil || headRO.RevisionID != restoredA.RevisionID || headRO.Content != "" {
		t.Fatalf("ro HeadRuleRevision = %+v err=%v, want %s", headRO, err, restoredA.RevisionID)
	}
	histRO, err := ro.ListRuleRevisions(ctx, "rule.runner", RuleRevisionHistoryOptions{Scope: scope, IncludeContent: true})
	if err != nil || len(histRO) != 3 || histRO[0].RevisionID != revA.RevisionID || histRO[1].RevisionID != revB.RevisionID || histRO[2].RevisionID != restoredA.RevisionID {
		t.Fatalf("ro ListRuleRevisions mismatch: %+v err=%v", histRO, err)
	}
	oldAReplay, err := ro.GetRuleRevisionScoped(ctx, revA.RevisionID, ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || oldAReplay.Source != revA.Source || !slices.Equal(oldAReplay.Evidence, revA.Evidence) || oldAReplay.ReviewedBy != "alice" {
		t.Fatalf("ro GetRuleRevisionScoped(revA) mismatch: %+v err=%v", oldAReplay, err)
	}
	oldBReplay, err := ro.GetRuleRevisionScoped(ctx, revB.RevisionID, ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || oldBReplay.Source != revB.Source || !slices.Equal(oldBReplay.Evidence, revB.Evidence) || oldBReplay.ReviewedBy != "bob" {
		t.Fatalf("ro GetRuleRevisionScoped(revB) mismatch: %+v err=%v", oldBReplay, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen writable and rebuild lexical, both semantic projections, and LTM projection.
	repo, err = OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	if err := repo.RebuildLexical(ctx); err != nil {
		t.Fatal(err)
	}
	builderRetrievable, err = NewSemanticBuilder(repo, embedder, SemanticBuilderOptions{InventoryPolicy: InventoryPolicyRetrievable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := builderRetrievable.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	semRetrievable, err = NewSemanticIndexWithOptions(repo, repo, embedder, SemanticIndexOptions{InventoryPolicy: InventoryPolicyRetrievable})
	if err != nil {
		t.Fatal(err)
	}
	builderAll, err = NewSemanticBuilder(repo, embedder, SemanticBuilderOptions{InventoryPolicy: InventoryPolicyProjectAll})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := builderAll.Refresh(ctx, scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	semAll, err := NewSemanticIndexWithOptions(repo, repo, embedder, SemanticIndexOptions{InventoryPolicy: InventoryPolicyProjectAll})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.RebuildProjection(ctx, scope); err != nil {
		t.Fatal(err)
	}

	assertOnlyRestored := func(label string, ids []string) {
		t.Helper()
		for _, forbidden := range []string{revA.RevisionID, revB.RevisionID} {
			if slices.Contains(ids, forbidden) {
				t.Fatalf("%s leaked %s: got %v", label, forbidden, ids)
			}
		}
		if !slices.Contains(ids, restoredA.RevisionID) {
			t.Fatalf("%s missing restored revision %s: got %v", label, restoredA.RevisionID, ids)
		}
	}

	if eff, err := repo.EffectiveRuleRevision(ctx, "rule.runner", ScopedReadOptions{Scope: scope, IncludeContent: true}); err != nil || eff.RevisionID != restoredA.RevisionID {
		t.Fatalf("post-rebuild EffectiveRuleRevision = %+v err=%v", eff, err)
	}
	if exact, err := repo.SearchExact(ctx, SearchRequest{Query: "alpha_runner", Scope: scope, Visibility: VisibilitySubtree}); err != nil || len(exact) != 1 || exact[0].Item.ID != restoredA.RevisionID {
		t.Fatalf("post-rebuild SearchExact(alpha_runner) = %+v err=%v", exact, err)
	}
	if exactB, err := repo.SearchExact(ctx, SearchRequest{Query: "beta_runner", Scope: scope, Visibility: VisibilitySubtree}); err != nil || len(exactB) != 0 {
		t.Fatalf("post-rebuild SearchExact(beta_runner) = %+v err=%v", exactB, err)
	}
	if lex, err := repo.SearchLexical(ctx, SearchRequest{Query: "alpha_runner", Scope: scope, Visibility: VisibilitySubtree}); err != nil || len(lex) != 1 || lex[0].Item.ID != restoredA.RevisionID {
		t.Fatalf("post-rebuild SearchLexical(alpha_runner) = %+v err=%v", lex, err)
	}
	if lexB, err := repo.SearchLexical(ctx, SearchRequest{Query: "beta_runner", Scope: scope, Visibility: VisibilitySubtree}); err != nil || len(lexB) != 0 {
		t.Fatalf("post-rebuild SearchLexical(beta_runner) = %+v err=%v", lexB, err)
	}
	queried, err := repo.Query(ctx, RepositoryQuery{Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true})
	if err != nil {
		t.Fatal(err)
	}
	var qIDs []string
	for _, it := range queried {
		qIDs = append(qIDs, it.ID)
	}
	assertOnlyRestored("Query", qIDs)

	proj, err := repo.QuerySharedPersistentProjection(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	var projIDs []string
	for _, it := range proj {
		projIDs = append(projIDs, it.ID)
	}
	assertOnlyRestored("QuerySharedPersistentProjection", projIDs)

	for label, idx := range map[string]*SemanticIndex{
		"semantic retrievable-v1": semRetrievable,
		"semantic project-all-v0": semAll,
	} {
		vecRes, err := idx.SearchVector(ctx, SearchRequest{Query: "Run verification", Scope: scope, Visibility: VisibilitySubtree, Limit: 10})
		if err != nil {
			t.Fatalf("%s SearchVector err: %v", label, err)
		}
		assertOnlyRestored(label, resultIDs(vecRes))
		hybRes, _, err := HybridRetrieveWithOptions(ctx, repo, SearchRequest{
			Query: "Run verification with beta_runner", Scope: scope, Visibility: VisibilitySubtree, Limit: 10,
		}, HybridRetrievalOptions{Vector: idx, Mode: RetrievalActive})
		if err != nil {
			t.Fatalf("%s HybridRetrieve err: %v", label, err)
		}
		assertOnlyRestored(label+" hybrid", resultIDs(hybRes))
	}

	ltmBytes, err := os.ReadFile(filepath.Join(dir, "context-ltm.md"))
	if err != nil {
		t.Fatal(err)
	}
	ltm := string(ltmBytes)
	if !strings.Contains(ltm, restoredA.RevisionID) || !strings.Contains(ltm, "alpha_runner") {
		t.Fatalf("context-ltm.md missing restored revision %s:\n%s", restoredA.RevisionID, ltm)
	}
	if strings.Contains(ltm, revA.RevisionID) || strings.Contains(ltm, revB.RevisionID) || strings.Contains(ltm, "beta_runner") {
		t.Fatalf("context-ltm.md leaked old revision IDs or content:\n%s", ltm)
	}

	// Audit log preserves all 3 append events in order, and old items/evidence remain readable.
	var eventCount int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM context_events WHERE event_type='rule_revision_append'`).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 3 {
		t.Fatalf("rule_revision_append event count = %d, want 3", eventCount)
	}
	if oldItemA, err := repo.Get(ctx, revA.RevisionID); err != nil || oldItemA.ContentHash != revA.ContentHash || !slices.Equal(oldItemA.Evidence, revA.Evidence) {
		t.Fatalf("Get(revA) after rebuild = %+v err=%v", oldItemA, err)
	}
	if oldItemB, err := repo.Get(ctx, revB.RevisionID); err != nil || oldItemB.ContentHash != revB.ContentHash || !slices.Equal(oldItemB.Evidence, revB.Evidence) {
		t.Fatalf("Get(revB) after rebuild = %+v err=%v", oldItemB, err)
	}
}

func TestListEffectiveRuleRevisionsFiltersScopeStatusAndWindow(t *testing.T) {
	t.Parallel()
	baseTime := time.Date(2026, 4, 2, 9, 0, 0, 0, time.UTC)
	ctx := WithEvaluationTime(context.Background(), baseTime)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "context.sqlite")
	repo, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	scopeA := Scope{ProjectID: "proj-a", TeamID: "team"}
	scopeB := Scope{ProjectID: "proj-b", TeamID: "team"}
	reviewed := baseTime.Add(-time.Hour)
	reviewedLater := baseTime.Add(-10 * time.Minute)
	future := baseTime.Add(time.Hour)
	expired := baseTime.Add(-time.Minute)

	// Active chain: rev1 superseded by rev2, followed by pending and rejected tails.
	r1, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.alpha", Kind: ContextConvention, Content: "alpha v1",
		Scope: scopeA, Source: SourceRef{Type: "review", Ref: "1"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "op", ReviewedAt: &reviewed,
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.alpha", SupersedesRevisionID: r1.RevisionID, Kind: ContextConvention, Content: "alpha v2",
		Scope: scopeA, Source: SourceRef{Type: "review", Ref: "2"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "op", ReviewedAt: &reviewedLater,
	})
	if err != nil {
		t.Fatal(err)
	}
	rPend, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.alpha", SupersedesRevisionID: r2.RevisionID, Kind: ContextConvention, Content: "alpha pending",
		Scope: scopeA, Source: SourceRef{Type: "manual", Ref: "3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.alpha", SupersedesRevisionID: rPend.RevisionID, Kind: ContextConvention, Content: "alpha rejected",
		Scope: scopeA, Source: SourceRef{Type: "review", Ref: "4"},
		ReviewStatus: RuleReviewRejected, ReviewedBy: "op", ReviewedAt: &reviewedLater,
	}); err != nil {
		t.Fatal(err)
	}
	// Second effective rule (sorted after alpha).
	rBeta, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.beta", Kind: ContextConvention, Content: "beta v1",
		Scope: scopeA, Source: SourceRef{Type: "review", Ref: "b1"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "op", ReviewedAt: &reviewed,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Not-yet-valid, expired, and foreign-project rules must be excluded.
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.future", Kind: ContextConvention, Content: "future",
		Scope: scopeA, Source: SourceRef{Type: "review", Ref: "f1"},
		ValidFrom: &future, ReviewStatus: RuleReviewApproved, ReviewedBy: "op", ReviewedAt: &reviewed,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.expired", Kind: ContextConvention, Content: "expired",
		Scope: scopeA, Source: SourceRef{Type: "review", Ref: "e1"},
		ExpiresAt: &expired, ReviewStatus: RuleReviewApproved, ReviewedBy: "op", ReviewedAt: &reviewed,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.alpha", Kind: ContextConvention, Content: "other project alpha",
		Scope: scopeB, Source: SourceRef{Type: "review", Ref: "x1"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "op", ReviewedAt: &reviewed,
	}); err != nil {
		t.Fatal(err)
	}

	// Default IncludeContent=false omits content and orders by rule_key ASC.
	meta, err := repo.ListEffectiveRuleRevisions(ctx, ScopedReadOptions{Scope: scopeA})
	if err != nil {
		t.Fatal(err)
	}
	if len(meta) != 2 || meta[0].RevisionID != r2.RevisionID || meta[1].RevisionID != rBeta.RevisionID {
		t.Fatalf("ListEffectiveRuleRevisions(meta) = %+v, want [%s, %s]", meta, r2.RevisionID, rBeta.RevisionID)
	}
	if meta[0].Content != "" || meta[1].Content != "" {
		t.Fatalf("expected content omitted by default, got %+v", meta)
	}
	full, err := repo.ListEffectiveRuleRevisions(ctx, ScopedReadOptions{Scope: scopeA, IncludeContent: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 2 || full[0].Content != "alpha v2" || full[1].Content != "beta v1" {
		t.Fatalf("ListEffectiveRuleRevisions(full) = %+v", full)
	}

	// RuleRevisionContextItem produces a non-superseded reserved rule_revision item.
	item := RuleRevisionContextItem(full[0])
	if item.ID != r2.RevisionID || item.SupersededBy != "" || item.Source.Type != SourceTypeRuleRevision || item.ContentHash != r2.ContentHash {
		t.Fatalf("RuleRevisionContextItem mismatch: %+v", item)
	}

	// Pre-migration-14 read-only store reports ErrRuleRevisionsUnavailable.
	preV14 := &SQLiteRepository{db: nil, schemaVersion: schemaVersionRuleRevisions - 1}
	if _, err := preV14.ListEffectiveRuleRevisions(ctx, ScopedReadOptions{Scope: scopeA}); !errors.Is(err, ErrRuleRevisionsUnavailable) {
		t.Fatalf("legacy ListEffectiveRuleRevisions err = %v, want ErrRuleRevisionsUnavailable", err)
	}
}
