package context

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestGenericMethodsRefuseReservedSourceType(t *testing.T) {
	reserved := SourceRef{Type: SourceTypeConsolidationProposal, Ref: "consolidation-x"}
	binding := CandidateBinding{Evidence: EvidenceRef{Type: "operator_evidence", Ref: "bypass"}}
	cases := []struct {
		name string
		call func(repo *SQLiteRepository, candidateID string) error
		want error
	}{
		{name: "append", call: func(repo *SQLiteRepository, _ string) error {
			return repo.Append(context.Background(), ContextItem{Kind: ContextDecision, Content: "forged", Scope: consolidationTestScope, Source: reserved})
		}, want: ErrReservedSourceType},
		{name: "append reducer", call: func(repo *SQLiteRepository, _ string) error {
			return repo.AppendReducer(context.Background(), ContextItem{Kind: ContextDecision, Content: "forged", Scope: consolidationTestScope, Source: reserved})
		}, want: ErrReservedSourceType},
		{name: "upsert reserved candidate", call: func(repo *SQLiteRepository, _ string) error {
			_, err := repo.UpsertCandidate(context.Background(), ContextItem{Kind: ContextDecision, Content: "forged", Scope: consolidationTestScope, Source: reserved, Lifecycle: LifecycleCandidate})
			return err
		}, want: ErrReservedSourceType},
		{name: "upsert over reserved candidate", call: func(repo *SQLiteRepository, _ string) error {
			_, err := repo.UpsertCandidate(context.Background(), ContextItem{Kind: ContextDecision, Content: "merged guidance", Scope: consolidationTestScope, Source: SourceRef{Type: "shared_memory_candidate"}, Lifecycle: LifecycleCandidate})
			return err
		}, want: ErrCandidateIdentityConflict},
		{name: "confirm", call: func(repo *SQLiteRepository, id string) error {
			return repo.ConfirmCandidates(context.Background(), []string{id}, binding)
		}, want: ErrReservedSourceType},
		{name: "bind", call: func(repo *SQLiteRepository, id string) error {
			return repo.BindCandidates(context.Background(), []string{id}, binding)
		}, want: ErrReservedSourceType},
		{name: "reject", call: func(repo *SQLiteRepository, id string) error {
			return repo.UpdateLifecycle(context.Background(), []string{id}, LifecycleRejected)
		}, want: ErrReservedSourceType},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newConsolidationTestRepo(t)
			seedTwoConsolidationSources(t, repo)
			proposal := mustCreateConsolidation(t, repo, "merged guidance", "src-a", "src-b")
			before := mustRevision(t, repo)
			if err := tc.call(repo, proposal.CandidateContextItemID); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if after := mustRevision(t, repo); after != before {
				t.Fatalf("refused call wrote records: revision %d -> %d", before, after)
			}
			candidate, err := repo.Get(context.Background(), proposal.CandidateContextItemID)
			if err != nil || candidate.Lifecycle != LifecycleCandidate || candidate.Source.Type != SourceTypeConsolidationProposal {
				t.Fatalf("candidate changed: %+v err=%v", candidate, err)
			}
		})
	}
}

func TestGenericSupersessionReplacesApprovedConsolidation(t *testing.T) {
	ctx := context.Background()
	repo := newConsolidationTestRepo(t)
	seedTwoConsolidationSources(t, repo)
	proposal := mustCreateConsolidation(t, repo, "merged guidance", "src-a", "src-b")
	if _, err := repo.ApproveConsolidationProposal(ctx, consolidationReview(proposal.ID, "explicit operator approval")); err != nil {
		t.Fatal(err)
	}
	approved, err := repo.Get(ctx, proposal.CandidateContextItemID)
	if err != nil || approved.Lifecycle != LifecycleConfirmed {
		t.Fatalf("approved consolidation = %+v err=%v", approved, err)
	}

	replacement := ContextItem{ID: "ctx-replacement", Kind: ContextDecision, Content: "replacement guidance", Scope: consolidationTestScope, Lifecycle: LifecycleConfirmed}
	if err := repo.Append(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkSuperseded(ctx, []string{approved.ID}, replacement.ID); err != nil {
		t.Fatalf("MarkSuperseded approved consolidation: %v", err)
	}
	superseded, err := repo.Get(ctx, approved.ID)
	if err != nil || superseded.SupersededBy != replacement.ID {
		t.Fatalf("approved consolidation superseded_by = %q err=%v, want %q", superseded.SupersededBy, err, replacement.ID)
	}
	if n := countRows(t, repo, "SELECT COUNT(*) FROM context_edges WHERE from_id=? AND relation='supersedes' AND to_id=?", approved.ID, replacement.ID); n != 1 {
		t.Fatalf("supersedes edges = %d, want 1", n)
	}
	if n := countRows(t, repo, "SELECT COUNT(*) FROM context_events WHERE event_type='supersede' AND item_id=?", approved.ID); n != 1 {
		t.Fatalf("supersede events = %d, want 1", n)
	}
}

func TestAppendDeduplicationKeepsReservedProvenance(t *testing.T) {
	repo := newConsolidationTestRepo(t)
	seedTwoConsolidationSources(t, repo)
	proposal := mustCreateConsolidation(t, repo, "merged guidance", "src-a", "src-b")
	if err := repo.Append(context.Background(), ContextItem{Kind: ContextDecision, Content: "merged guidance", Scope: consolidationTestScope, Source: SourceRef{Type: "memory"}, Lifecycle: LifecycleCandidate}); err != nil {
		t.Fatal(err)
	}
	candidate, err := repo.Get(context.Background(), proposal.CandidateContextItemID)
	if err != nil || candidate.Source != (SourceRef{Type: SourceTypeConsolidationProposal, Ref: proposal.ID}) {
		t.Fatalf("append rewrote reserved provenance: %+v err=%v", candidate.Source, err)
	}
}

func TestUpdateLifecycleOnlyRejectsCandidates(t *testing.T) {
	cases := []struct {
		name      string
		lifecycle ContextLifecycle
		target    ContextLifecycle
		id        string
		want      error
	}{
		{name: "candidate to rejected", lifecycle: LifecycleCandidate, target: LifecycleRejected, id: "item"},
		{name: "candidate to confirmed", lifecycle: LifecycleCandidate, target: LifecycleConfirmed, id: "item", want: ErrLifecycleTransition},
		{name: "rejected to confirmed", lifecycle: LifecycleRejected, target: LifecycleConfirmed, id: "item", want: ErrLifecycleTransition},
		{name: "confirmed to rejected", lifecycle: LifecycleConfirmed, target: LifecycleRejected, id: "item", want: ErrLifecycleTransition},
		{name: "rejected to rejected", lifecycle: LifecycleRejected, target: LifecycleRejected, id: "item", want: ErrLifecycleTransition},
		{name: "missing", lifecycle: LifecycleCandidate, target: LifecycleRejected, id: "missing", want: sql.ErrNoRows},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newConsolidationTestRepo(t)
			if err := repo.Append(context.Background(), ContextItem{ID: "item", Kind: ContextDecision, Content: "item", Scope: consolidationTestScope, Lifecycle: tc.lifecycle}); err != nil {
				t.Fatal(err)
			}
			err := repo.UpdateLifecycle(context.Background(), []string{tc.id}, tc.target)
			if (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			item, _ := repo.Get(context.Background(), "item")
			want := tc.lifecycle
			if tc.want == nil {
				want = tc.target
			}
			if item.Lifecycle != want {
				t.Fatalf("lifecycle = %s, want %s", item.Lifecycle, want)
			}
		})
	}
}

func TestGenericSupersessionRefusesRuleRevisions(t *testing.T) {
	ctx := context.Background()
	repo := newConsolidationTestRepo(t)
	reviewedAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	rev, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:      "rule.test-runner",
		Kind:         ContextConvention,
		Content:      "Run go test before committing",
		Scope:        consolidationTestScope,
		Source:       SourceRef{Type: "review", Ref: "rule-1"},
		ReviewStatus: RuleReviewApproved,
		ReviewedBy:   "reviewer",
		ReviewedAt:   &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	mirror, err := repo.Get(ctx, rev.RevisionID)
	if err != nil || mirror.Source.Type != SourceTypeRuleRevision || mirror.Lifecycle != LifecycleConfirmed {
		t.Fatalf("approved rule not projected as reserved row: %+v err=%v", mirror, err)
	}

	if err := repo.MarkSuperseded(ctx, []string{rev.RevisionID}, "ctx-replacement"); !errors.Is(err, ErrReservedSourceType) {
		t.Fatalf("MarkSuperseded err = %v, want ErrReservedSourceType", err)
	}

	if err := repo.Append(ctx, ContextItem{
		ID:        "ctx-worker-followup",
		Kind:      ContextConvention,
		Content:   "Run go test before committing with coverage",
		Scope:     consolidationTestScope,
		Source:    SourceRef{Type: "worker_memory_candidate", Ref: "run-1"},
		Metadata:  map[string]string{"supersedes_ids": rev.RevisionID},
		Lifecycle: LifecycleCandidate,
	}); err != nil {
		t.Fatal(err)
	}
	binding := CandidateBinding{Evidence: EvidenceRef{Type: EvidenceTypeOperatorApproval, Ref: "review-1"}}
	before := mustRevision(t, repo)
	err = repo.ConfirmCandidates(ctx, []string{"ctx-worker-followup"}, binding)
	if !errors.Is(err, ErrReservedSourceType) {
		t.Fatalf("ConfirmCandidates err = %v, want ErrReservedSourceType", err)
	}
	if after := mustRevision(t, repo); after != before {
		t.Fatalf("refused confirmation wrote records: revision %d -> %d", before, after)
	}
	kept, err := repo.Get(ctx, rev.RevisionID)
	if err != nil || kept.SupersededBy != "" {
		t.Fatalf("rule mirror changed: %+v err=%v", kept, err)
	}
	candidate, err := repo.Get(ctx, "ctx-worker-followup")
	if err != nil || candidate.Lifecycle != LifecycleCandidate {
		t.Fatalf("candidate changed: %+v err=%v", candidate, err)
	}
}
