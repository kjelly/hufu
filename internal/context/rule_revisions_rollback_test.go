package context

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type ruleRevisionStateSnapshot struct {
	revision   int64
	revisions  []string
	items      []string
	ftsIDs     []string
	edges      []string
	events     []string
	headID     string
	effective  string
	controlEff string
}

func captureRuleRevisionSnapshot(t *testing.T, ctx context.Context, repo *SQLiteRepository, scope Scope, ruleKey, controlKey string) ruleRevisionStateSnapshot {
	t.Helper()
	queryStrings := func(query string, args ...any) []string {
		rows, err := repo.db.QueryContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("snapshot query %q: %v", query, err)
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatalf("snapshot scan %q: %v", query, err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("snapshot rows %q: %v", query, err)
		}
		return out
	}

	rev, err := repo.Revision(ctx)
	if err != nil {
		t.Fatalf("snapshot Revision: %v", err)
	}
	headID := ""
	if h, err := repo.HeadRuleRevision(ctx, ruleKey, ScopedReadOptions{Scope: scope}); err == nil {
		headID = h.RevisionID
	} else if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("snapshot HeadRuleRevision: %v", err)
	}
	effID := ""
	if e, err := repo.EffectiveRuleRevision(ctx, ruleKey, ScopedReadOptions{Scope: scope}); err == nil {
		effID = e.RevisionID
	} else if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("snapshot EffectiveRuleRevision: %v", err)
	}
	controlEff := ""
	if controlKey != "" {
		if e, err := repo.EffectiveRuleRevision(ctx, controlKey, ScopedReadOptions{Scope: scope}); err == nil {
			controlEff = e.RevisionID
		} else if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("snapshot control EffectiveRuleRevision: %v", err)
		}
	}

	return ruleRevisionStateSnapshot{
		revision:   rev,
		revisions:  queryStrings(`SELECT revision_id || ':' || ordinal || ':' || COALESCE(supersedes_revision_id,'') || ':' || review_status FROM canonical_rule_revisions ORDER BY project_id, rule_key, ordinal`),
		items:      queryStrings(`SELECT id || ':' || COALESCE(superseded_by,'') FROM context_items ORDER BY id`),
		ftsIDs:     queryStrings(`SELECT id FROM context_items_fts ORDER BY id`),
		edges:      queryStrings(`SELECT from_id || ':' || relation || ':' || to_id FROM context_edges ORDER BY from_id, relation, to_id`),
		events:     queryStrings(`SELECT sequence || ':' || event_type || ':' || COALESCE(item_id,'') FROM context_events ORDER BY sequence`),
		headID:     headID,
		effective:  effID,
		controlEff: controlEff,
	}
}

func assertRuleRevisionSnapshotEqual(t *testing.T, label string, got, want ruleRevisionStateSnapshot) {
	t.Helper()
	if got.revision != want.revision {
		t.Fatalf("%s revision = %d, want %d", label, got.revision, want.revision)
	}
	if got.headID != want.headID || got.effective != want.effective || got.controlEff != want.controlEff {
		t.Fatalf("%s ids = head:%s eff:%s ctrl:%s, want head:%s eff:%s ctrl:%s", label, got.headID, got.effective, got.controlEff, want.headID, want.effective, want.controlEff)
	}
	if !slices.Equal(got.revisions, want.revisions) {
		t.Fatalf("%s canonical_rule_revisions changed:\ngot:  %v\nwant: %v", label, got.revisions, want.revisions)
	}
	if !slices.Equal(got.items, want.items) {
		t.Fatalf("%s context_items changed:\ngot:  %v\nwant: %v", label, got.items, want.items)
	}
	if !slices.Equal(got.ftsIDs, want.ftsIDs) {
		t.Fatalf("%s context_items_fts changed:\ngot:  %v\nwant: %v", label, got.ftsIDs, want.ftsIDs)
	}
	if !slices.Equal(got.edges, want.edges) {
		t.Fatalf("%s context_edges changed:\ngot:  %v\nwant: %v", label, got.edges, want.edges)
	}
	if !slices.Equal(got.events, want.events) {
		t.Fatalf("%s context_events changed:\ngot:  %v\nwant: %v", label, got.events, want.events)
	}
}

func TestRuleRevisionsConcurrentApprovedWritersResubmitAndHeadLookup(t *testing.T) {
	baseTime := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	ctx := WithEvaluationTime(context.Background(), baseTime)
	path := filepath.Join(t.TempDir(), "context.sqlite")

	w1, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w1.Close() }()
	w2, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w2.Close() }()

	scope := Scope{ProjectID: "proj-shared", TeamID: "team-a"}
	reviewedAt := baseTime.Add(-time.Minute)
	v1, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:      "rule.shared",
		Kind:         ContextConvention,
		Content:      "Shared rule v1",
		Scope:        scope,
		Source:       SourceRef{Type: "manual", Ref: "init"},
		ReviewStatus: RuleReviewApproved,
		ReviewedBy:   "alice",
		ReviewedAt:   &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	type candidate struct {
		writer   *SQLiteRepository
		author   string
		content  string
		rev      RuleRevision
		err      error
		refLabel string
	}
	candidates := []*candidate{
		{writer: w1, author: "alice", content: "Shared rule v2 by alice", refLabel: "pr-alice"},
		{writer: w2, author: "bob", content: "Shared rule v2 by bob", refLabel: "pr-bob"},
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, c := range candidates {
		wg.Add(1)
		go func(cand *candidate) {
			defer wg.Done()
			<-start
			cand.rev, cand.err = cand.writer.AppendRuleRevision(ctx, AppendRuleRevisionInput{
				RuleKey:              "rule.shared",
				SupersedesRevisionID: v1.RevisionID,
				Kind:                 ContextConvention,
				Content:              cand.content,
				Scope:                scope,
				Source:               SourceRef{Type: "review", Ref: cand.refLabel},
				ReviewStatus:         RuleReviewApproved,
				ReviewedBy:           cand.author,
				ReviewedAt:           &reviewedAt,
			})
		}(c)
	}
	close(start)
	wg.Wait()

	var winner, loser *candidate
	for _, c := range candidates {
		switch {
		case c.err == nil:
			if winner != nil {
				t.Fatalf("expected single winner, got two: %s and %s", winner.author, c.author)
			}
			winner = c
		case errors.Is(c.err, ErrRuleRevisionConflict):
			if loser != nil {
				t.Fatalf("expected single loser, got two conflicts: %v and %v", loser.err, c.err)
			}
			loser = c
		default:
			t.Fatalf("unexpected error for %s: %v", c.author, c.err)
		}
	}
	if winner == nil || loser == nil {
		t.Fatalf("expected 1 winner and 1 conflict loser, got winner=%v loser=%v", winner, loser)
	}

	// Verify loser left zero effects in any table.
	var loserRows int
	if err := w1.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM canonical_rule_revisions WHERE content=? OR reviewed_by=? AND revision_id<>?`, loser.content, loser.author, v1.RevisionID).Scan(&loserRows); err != nil {
		t.Fatal(err)
	}
	if loserRows != 0 {
		t.Fatalf("loser wrote %d rows to canonical_rule_revisions", loserRows)
	}
	snapAfterRace := captureRuleRevisionSnapshot(t, ctx, w1, scope, "rule.shared", "")
	if snapAfterRace.headID != winner.rev.RevisionID || snapAfterRace.effective != winner.rev.RevisionID {
		t.Fatalf("after race head=%s eff=%s, want winner=%s", snapAfterRace.headID, snapAfterRace.effective, winner.rev.RevisionID)
	}
	if len(snapAfterRace.revisions) != 2 || len(snapAfterRace.items) != 2 || len(snapAfterRace.ftsIDs) != 2 || len(snapAfterRace.edges) != 1 {
		t.Fatalf("unexpected post-race state: %+v", snapAfterRace)
	}

	// Retrying with the stale predecessor must still fail with ErrRuleRevisionConflict.
	if _, err := loser.writer.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.shared",
		SupersedesRevisionID: v1.RevisionID,
		Kind:                 ContextConvention,
		Content:              loser.content,
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: loser.refLabel},
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           loser.author,
		ReviewedAt:           &reviewedAt,
	}); !errors.Is(err, ErrRuleRevisionConflict) {
		t.Fatalf("stale retry err = %v, want ErrRuleRevisionConflict", err)
	}

	// Inspect metadata-only head and explicitly resubmit against winner.
	headMeta, err := loser.writer.HeadRuleRevision(ctx, "rule.shared", ScopedReadOptions{Scope: scope})
	if err != nil {
		t.Fatalf("HeadRuleRevision err: %v", err)
	}
	if headMeta.RevisionID != winner.rev.RevisionID || headMeta.Content != "" || headMeta.Ordinal != 2 {
		t.Fatalf("unexpected head metadata: %+v", headMeta)
	}
	// Scope enforcement on HeadRuleRevision.
	if _, err := loser.writer.HeadRuleRevision(ctx, "rule.shared", ScopedReadOptions{Scope: Scope{ProjectID: "proj-shared", TeamID: "team-wrong"}}); !errors.Is(err, ErrReadScopeDenied) {
		t.Fatalf("wrong team HeadRuleRevision err = %v, want ErrReadScopeDenied", err)
	}
	if _, err := loser.writer.HeadRuleRevision(ctx, "rule.missing", ScopedReadOptions{Scope: scope}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing HeadRuleRevision err = %v, want sql.ErrNoRows", err)
	}

	resubmitted, err := loser.writer.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.shared",
		SupersedesRevisionID: headMeta.RevisionID,
		Kind:                 ContextConvention,
		Content:              loser.content,
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: loser.refLabel + "-retry"},
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           loser.author,
		ReviewedAt:           &reviewedAt,
	})
	if err != nil {
		t.Fatalf("explicit resubmission failed: %v", err)
	}
	if resubmitted.Ordinal != 3 || resubmitted.SupersedesRevisionID != winner.rev.RevisionID {
		t.Fatalf("unexpected resubmitted revision: %+v", resubmitted)
	}

	// Advance past 100 revisions (beyond ListRuleRevisions default limit) and end on a pending tail.
	curHead := resubmitted
	for i := 4; i <= 105; i++ {
		next, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
			RuleKey:              "rule.shared",
			SupersedesRevisionID: curHead.RevisionID,
			Kind:                 ContextConvention,
			Content:              fmt.Sprintf("Shared rule v%d", i),
			Scope:                scope,
			Source:               SourceRef{Type: "manual", Ref: fmt.Sprintf("step-%d", i)},
			ReviewStatus:         RuleReviewApproved,
			ReviewedBy:           "alice",
			ReviewedAt:           &reviewedAt,
		})
		if err != nil {
			t.Fatalf("append v%d: %v", i, err)
		}
		curHead = next
	}
	pendingTail, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.shared",
		SupersedesRevisionID: curHead.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Pending tail draft",
		Scope:                scope,
		Source:               SourceRef{Type: "manual", Ref: "pending-tail"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defaultList, err := w2.ListRuleRevisions(ctx, "rule.shared", RuleRevisionHistoryOptions{Scope: scope})
	if err != nil || len(defaultList) != 100 {
		t.Fatalf("default ListRuleRevisions len=%d err=%v, want 100", len(defaultList), err)
	}
	headTail, err := w2.HeadRuleRevision(ctx, "rule.shared", ScopedReadOptions{Scope: scope})
	if err != nil || headTail.RevisionID != pendingTail.RevisionID || headTail.Ordinal != 106 {
		t.Fatalf("HeadRuleRevision with pending tail >100 = %+v err=%v, want %s", headTail, err, pendingTail.RevisionID)
	}
	eff, err := w2.EffectiveRuleRevision(ctx, "rule.shared", ScopedReadOptions{Scope: scope})
	if err != nil || eff.RevisionID != curHead.RevisionID {
		t.Fatalf("EffectiveRuleRevision with pending tail = %+v err=%v, want %s", eff, err, curHead.RevisionID)
	}
	if _, err := w2.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.shared",
		SupersedesRevisionID: eff.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Cannot skip pending tail",
		Scope:                scope,
		Source:               SourceRef{Type: "manual"},
	}); !errors.Is(err, ErrRuleRevisionConflict) {
		t.Fatalf("skipping pending tail err = %v, want ErrRuleRevisionConflict", err)
	}
	afterTail, err := w2.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.shared",
		SupersedesRevisionID: headTail.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Approved after pending tail",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "after-tail"},
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           "bob",
		ReviewedAt:           &reviewedAt,
	})
	if err != nil || afterTail.Ordinal != 107 {
		t.Fatalf("resubmit after pending tail = %+v err=%v, want ordinal 107", afterTail, err)
	}
}

func TestRuleRevisionsRollbackRaceAndValidation(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)
	ctx := WithEvaluationTime(context.Background(), baseTime)
	path := filepath.Join(t.TempDir(), "context.sqlite")

	w1, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w1.Close() }()
	w2, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w2.Close() }()

	scope := Scope{ProjectID: "proj-rb", TeamID: "team-a"}
	reviewedAt := baseTime.Add(-time.Hour)
	futureFrom := baseTime.Add(time.Hour)
	pastUntil := baseTime.Add(-time.Minute)
	pastExp := baseTime.Add(-2 * time.Minute)

	revA, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.rb", Kind: ContextConvention, Content: "Version A", Scope: scope,
		Source: SourceRef{Type: "review", Ref: "pr-a", Path: "docs/rb.md"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	revPending, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.rb", SupersedesRevisionID: revA.RevisionID, Kind: ContextConvention, Content: "Pending", Scope: scope,
		Source: SourceRef{Type: "manual", Ref: "draft"},
	})
	if err != nil {
		t.Fatal(err)
	}
	revRejected, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.rb", SupersedesRevisionID: revPending.RevisionID, Kind: ContextConvention, Content: "Rejected", Scope: scope,
		Source: SourceRef{Type: "review", Ref: "pr-rej"},
		ReviewStatus: RuleReviewRejected, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	revFuture, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.rb", SupersedesRevisionID: revRejected.RevisionID, Kind: ContextConvention, Content: "Future", Scope: scope,
		Source: SourceRef{Type: "review", Ref: "pr-future"}, ValidFrom: &futureFrom,
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	revPastUntil, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.rb", SupersedesRevisionID: revFuture.RevisionID, Kind: ContextConvention, Content: "Past valid_until", Scope: scope,
		Source: SourceRef{Type: "review", Ref: "pr-until"}, ValidUntil: &pastUntil,
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	revExpired, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.rb", SupersedesRevisionID: revPastUntil.RevisionID, Kind: ContextConvention, Content: "Expired", Scope: scope,
		Source: SourceRef{Type: "review", Ref: "pr-exp"}, ExpiresAt: &pastExp,
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherRule, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.other", Kind: ContextConvention, Content: "Other rule", Scope: scope,
		Source: SourceRef{Type: "review", Ref: "pr-other"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	privateRev, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.private", Kind: ContextConvention, Content: "Private agent rule",
		Scope: Scope{ProjectID: "proj-rb", TeamID: "team-a", AgentID: "agent-secret"},
		Source: SourceRef{Type: "review", Ref: "pr-priv"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	revB, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.rb", SupersedesRevisionID: revExpired.RevisionID, Kind: ContextConvention, Content: "Version B", Scope: scope,
		Source: SourceRef{Type: "review", Ref: "pr-b"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "bob", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		input   RollbackRuleRevisionInput
		wantErr error
	}{
		{
			name:    "wrong project",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: Scope{ProjectID: "proj-other", TeamID: "team-a"}, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revA.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrReadScopeDenied,
		},
		{
			name:    "wrong team",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: Scope{ProjectID: "proj-rb", TeamID: "team-other"}, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revA.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrReadScopeDenied,
		},
		{
			name:    "private agent scope mismatch",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.private", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: privateRev.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrReadScopeDenied,
		},
		{
			name:    "exact scope mismatch with visible shared target",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: Scope{ProjectID: "proj-rb", TeamID: "team-a", AgentID: "agent-a"}, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revA.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "wrong rule key",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: otherRule.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "unknown target id",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: "rev-missing", ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "pending target",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revPending.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "rejected target",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revRejected.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "future valid_from target",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revFuture.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "past valid_until target",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revPastUntil.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "expired target",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revExpired.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "target equals expected head",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revB.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "missing reviewer",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revA.RevisionID, ReviewedAt: &baseTime},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "missing reviewed_at",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revA.RevisionID, ReviewedBy: "carol"},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "stale expected head",
			input:   RollbackRuleRevisionInput{RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revExpired.RevisionID, TargetRevisionID: revA.RevisionID, ReviewedBy: "carol", ReviewedAt: &baseTime},
			wantErr: ErrRuleRevisionConflict,
		},
	}

	snapBefore := captureRuleRevisionSnapshot(t, ctx, w1, scope, "rule.rb", "rule.other")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := w1.RollbackRuleRevision(ctx, tc.input); !errors.Is(err, tc.wantErr) {
				t.Fatalf("RollbackRuleRevision err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	assertRuleRevisionSnapshotEqual(t, "after invalid rollbacks", captureRuleRevisionSnapshot(t, ctx, w1, scope, "rule.rb", "rule.other"), snapBefore)

	// Race rollback against concurrent edit from revB.
	start := make(chan struct{})
	var rbErr, editErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, rbErr = w1.RollbackRuleRevision(ctx, RollbackRuleRevisionInput{
			RuleKey: "rule.rb", Scope: scope, ExpectedHeadRevisionID: revB.RevisionID, TargetRevisionID: revA.RevisionID,
			ReviewedBy: "carol", ReviewedAt: &baseTime,
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, editErr = w2.AppendRuleRevision(ctx, AppendRuleRevisionInput{
			RuleKey: "rule.rb", SupersedesRevisionID: revB.RevisionID, Kind: ContextConvention, Content: "Version C", Scope: scope,
			Source: SourceRef{Type: "review", Ref: "pr-c"},
			ReviewStatus: RuleReviewApproved, ReviewedBy: "dave", ReviewedAt: &baseTime,
		})
	}()
	close(start)
	wg.Wait()

	if (rbErr == nil) == (editErr == nil) {
		t.Fatalf("expected exactly one winner between rollback and edit, got rbErr=%v editErr=%v", rbErr, editErr)
	}
	loserErr := rbErr
	if loserErr == nil {
		loserErr = editErr
	}
	if !errors.Is(loserErr, ErrRuleRevisionConflict) {
		t.Fatalf("loser err = %v, want ErrRuleRevisionConflict", loserErr)
	}
	hist, err := w1.ListRuleRevisions(ctx, "rule.rb", RuleRevisionHistoryOptions{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 8 || hist[len(hist)-1].Ordinal != 8 || hist[len(hist)-1].SupersedesRevisionID != revB.RevisionID {
		t.Fatalf("expected linear chain of 8 revisions after race, got len=%d last=%+v", len(hist), hist[len(hist)-1])
	}
}

func TestRuleRevisionsCrossProjectIsolationAndProjectionRollback(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 9, 0, 0, 0, time.UTC)
	ctx := WithEvaluationTime(context.Background(), baseTime)
	path := filepath.Join(t.TempDir(), "context.sqlite")

	w1, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w1.Close() }()
	w2, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w2.Close() }()

	scopeA := Scope{ProjectID: "proj-a", TeamID: "team-a"}
	scopeB := Scope{ProjectID: "proj-b", TeamID: "team-a"}
	reviewedAt := baseTime.Add(-time.Minute)

	ctrl, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.control", Kind: ContextConvention, Content: "Control rule untouched", Scope: scopeA,
		Source: SourceRef{Type: "review", Ref: "pr-ctrl"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	headA1, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.same", Kind: ContextConvention, Content: "proj-a v1", Scope: scopeA,
		Source: SourceRef{Type: "review", Ref: "pr-a1"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	headA2, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.same", SupersedesRevisionID: headA1.RevisionID, Kind: ContextConvention, Content: "proj-a v2", Scope: scopeA,
		Source: SourceRef{Type: "review", Ref: "pr-a2"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	headB1, err := w2.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.same", Kind: ContextConvention, Content: "proj-b v1", Scope: scopeB,
		Source: SourceRef{Type: "review", Ref: "pr-b1"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "bob", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	headB2, err := w2.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.same", SupersedesRevisionID: headB1.RevisionID, Kind: ContextConvention, Content: "proj-b v2", Scope: scopeB,
		Source: SourceRef{Type: "review", Ref: "pr-b2"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "bob", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Concurrently rollback proj-a and edit/rollback proj-b on the same RuleKey.
	start := make(chan struct{})
	var errA, errB error
	var rbA, rbB RuleRevision
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		rbA, errA = w1.RollbackRuleRevision(ctx, RollbackRuleRevisionInput{
			RuleKey: "rule.same", Scope: scopeA, ExpectedHeadRevisionID: headA2.RevisionID, TargetRevisionID: headA1.RevisionID,
			ReviewedBy: "alice", ReviewedAt: &baseTime,
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		rbB, errB = w2.RollbackRuleRevision(ctx, RollbackRuleRevisionInput{
			RuleKey: "rule.same", Scope: scopeB, ExpectedHeadRevisionID: headB2.RevisionID, TargetRevisionID: headB1.RevisionID,
			ReviewedBy: "bob", ReviewedAt: &baseTime,
		})
	}()
	close(start)
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("cross-project rollbacks must both succeed: errA=%v errB=%v", errA, errB)
	}
	if effA, err := w1.EffectiveRuleRevision(ctx, "rule.same", ScopedReadOptions{Scope: scopeA}); err != nil || effA.RevisionID != rbA.RevisionID {
		t.Fatalf("proj-a effective = %+v err=%v, want %s", effA, err, rbA.RevisionID)
	}
	if effB, err := w2.EffectiveRuleRevision(ctx, "rule.same", ScopedReadOptions{Scope: scopeB}); err != nil || effB.RevisionID != rbB.RevisionID {
		t.Fatalf("proj-b effective = %+v err=%v, want %s", effB, err, rbB.RevisionID)
	}

	// Fail context_events insert AFTER projectApprovedRuleRevisionTx runs.
	snapBefore := captureRuleRevisionSnapshot(t, ctx, w1, scopeA, "rule.same", "rule.control")
	if _, err := w1.db.ExecContext(ctx, `CREATE TRIGGER fail_approved_rule_event BEFORE INSERT ON context_events WHEN NEW.event_type='rule_revision_append' BEGIN SELECT RAISE(ABORT, 'forced approved event failure'); END;`); err != nil {
		t.Fatal(err)
	}

	if _, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.same", SupersedesRevisionID: rbA.RevisionID, Kind: ContextConvention, Content: "Must roll back approved append", Scope: scopeA,
		Source: SourceRef{Type: "review", Ref: "pr-fail-append"},
		ReviewStatus: RuleReviewApproved, ReviewedBy: "alice", ReviewedAt: &baseTime,
	}); err == nil || !strings.Contains(err.Error(), "forced approved event failure") {
		t.Fatalf("expected forced event failure on approved append, got %v", err)
	}
	assertRuleRevisionSnapshotEqual(t, "after failed approved append", captureRuleRevisionSnapshot(t, ctx, w1, scopeA, "rule.same", "rule.control"), snapBefore)

	if _, err := w1.RollbackRuleRevision(ctx, RollbackRuleRevisionInput{
		RuleKey: "rule.same", Scope: scopeA, ExpectedHeadRevisionID: rbA.RevisionID, TargetRevisionID: headA2.RevisionID,
		ReviewedBy: "alice", ReviewedAt: &baseTime,
	}); err == nil || !strings.Contains(err.Error(), "forced approved event failure") {
		t.Fatalf("expected forced event failure on rollback, got %v", err)
	}
	assertRuleRevisionSnapshotEqual(t, "after failed rollback", captureRuleRevisionSnapshot(t, ctx, w1, scopeA, "rule.same", "rule.control"), snapBefore)

	if gotCtrl, err := w1.EffectiveRuleRevision(ctx, "rule.control", ScopedReadOptions{Scope: scopeA}); err != nil || gotCtrl.RevisionID != ctrl.RevisionID {
		t.Fatalf("control rule affected: %+v err=%v", gotCtrl, err)
	}
	if effB, err := w2.EffectiveRuleRevision(ctx, "rule.same", ScopedReadOptions{Scope: scopeB}); err != nil || effB.RevisionID != rbB.RevisionID {
		t.Fatalf("proj-b affected by proj-a failure: %+v err=%v", effB, err)
	}
}

func TestRuleRevisionsRollbackPreservesRedactedCanonicalFields(t *testing.T) {
	baseTime := time.Date(2026, 4, 5, 12, 0, 0, 0, time.UTC)
	ctx := WithEvaluationTime(context.Background(), baseTime)
	path := filepath.Join(t.TempDir(), "context.sqlite")

	repo, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	scope := Scope{ProjectID: "proj-rollback-redacted", TeamID: "team-a"}
	reviewedAt := baseTime.Add(-time.Minute)
	revA, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:      "rule.redacted",
		Kind:         ContextConvention,
		Content:      "Inspect ?session=readonly before running",
		Scope:        scope,
		Source:       SourceRef{Type: "review", Ref: "pr-a", Path: "docs/run?session=readonly.md"},
		Evidence:     []EvidenceRef{{Type: "reference", Ref: "?session=readonly"}},
		ReviewStatus: RuleReviewApproved,
		ReviewedBy:   "alice",
		ReviewedAt:   &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(revA.Content, "session=readonly") || !strings.Contains(revA.Content, "<REDACTED") {
		t.Fatalf("test setup did not redact content: %q", revA.Content)
	}
	revB, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.redacted",
		SupersedesRevisionID: revA.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Version B",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "pr-b"},
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           "bob",
		ReviewedAt:           &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	reviewedRollback := baseTime.Add(-30 * time.Second)
	restored, err := repo.RollbackRuleRevision(ctx, RollbackRuleRevisionInput{
		RuleKey:                "rule.redacted",
		Scope:                  scope,
		ExpectedHeadRevisionID: revB.RevisionID,
		TargetRevisionID:       revA.RevisionID,
		ReviewedBy:             "carol",
		ReviewedAt:             &reviewedRollback,
	})
	if err != nil {
		t.Fatal(err)
	}

	if restored.Content != revA.Content || restored.ContentHash != revA.ContentHash {
		t.Fatalf("rollback re-redacted canonical content: got=%q/%s want=%q/%s", restored.Content, restored.ContentHash, revA.Content, revA.ContentHash)
	}
	if restored.Source.Path != revA.Source.Path {
		t.Fatalf("rollback re-redacted canonical source path: got=%q want=%q", restored.Source.Path, revA.Source.Path)
	}
	if !slices.Equal(restored.Evidence, revA.Evidence) {
		t.Fatalf("rollback re-redacted canonical evidence: got=%+v want=%+v", restored.Evidence, revA.Evidence)
	}
	stored, err := repo.GetRuleRevisionScoped(ctx, restored.RevisionID, ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Content != revA.Content || stored.ContentHash != revA.ContentHash || stored.Source.Path != revA.Source.Path || !slices.Equal(stored.Evidence, revA.Evidence) {
		t.Fatalf("stored rollback re-redacted canonical fields: got=%+v want=%+v", stored, revA)
	}
}
