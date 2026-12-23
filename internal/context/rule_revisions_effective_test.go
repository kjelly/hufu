package context

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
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
