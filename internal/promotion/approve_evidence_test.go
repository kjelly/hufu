package promotion

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kjelly/hufu/internal/agent"
	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/team"
)

func proposedSkillProposal(t *testing.T, repo *contextstore.SQLiteRepository, search string) Proposal {
	t.Helper()
	a := Analyzer{Repo: repo, Generator: &fakeGenerator{result: DraftResult{Type: TypeSkill, SkillName: "generated-check", Draft: conflictGateDraft}}, Policy: agent.DefaultMemoryLearningPolicy()}
	result, err := a.Analyze(context.Background(), AnalyzeOptions{ProjectID: "p", TeamID: "demo", PolicyVersion: "memory-policy-v1", TeamDir: filepath.Join(search, "demo")})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Proposals) != 1 || result.Proposals[0].Status != StatusProposed {
		t.Fatalf("analyze proposals = %+v, want one proposed", result.Proposals)
	}
	return result.Proposals[0]
}

// TestApproveRefusesStaleEvidence pins B6: approval checks the same source
// evidence apply does, so a proposal whose source changed after analyze is
// marked stale instead of approved.
func TestApproveRefusesStaleEvidence(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, repo *contextstore.SQLiteRepository)
		// staleAfter, when set, is the review policy's stale-after window.
		staleAfter time.Duration
		want       string
	}{
		{name: "aggregate revision moved", want: "aggregate changed", change: func(t *testing.T, repo *contextstore.SQLiteRepository) {
			if _, err := repo.ApplyExperienceObservation(context.Background(), contextstore.ExperienceObservation{
				IdempotencyKey: "later-use", ContextItemID: "pattern", PolicyVersion: "memory-policy-v1", ProjectID: "p",
				TaskID: "run-9/1", ObservedAt: time.Now().UTC(), AppliedDelta: 1,
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "source superseded", want: "changed", change: func(t *testing.T, repo *contextstore.SQLiteRepository) {
			replacement := contextstore.ContextItem{ID: "replacement", Kind: contextstore.ContextPattern, Content: "Generate code, then run the verifier twice", Scope: contextstore.Scope{ProjectID: "p", TeamID: "demo"}, Lifecycle: contextstore.LifecycleConfirmed, Metadata: map[string]string{"memory_lifetime": "persistent"}}
			if err := repo.Append(context.Background(), replacement); err != nil {
				t.Fatal(err)
			}
			if err := repo.MarkSuperseded(context.Background(), []string{"pattern"}, "replacement"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "source retired", want: "expired", change: func(t *testing.T, repo *contextstore.SQLiteRepository) {
			if err := repo.RetireConfirmed(context.Background(), []string{"pattern"}, "found wrong"); err != nil {
				t.Fatal(err)
			}
		}},
		// Nothing is written: the verification simply ages out of the window.
		{name: "source not verified within stale-after", want: "has not been verified", staleAfter: time.Nanosecond, change: func(*testing.T, *contextstore.SQLiteRepository) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo, search := newSkillPromotionFixture(t)
			p := proposedSkillProposal(t, repo, search)
			tc.change(t, repo)
			svc := Service{Repo: repo}
			if tc.staleAfter > 0 {
				svc.Policy = agent.DefaultMemoryLearningPolicy()
				svc.Policy.StaleAfter = tc.staleAfter
			}
			got, err := svc.Approve(ctx, p.ID, "p", "demo")
			if err == nil || !strings.Contains(err.Error(), "evidence is stale") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("approve err = %v, want stale evidence mentioning %q", err, tc.want)
			}
			if got.Status != StatusStale {
				t.Fatalf("returned status = %s, want stale", got.Status)
			}
			stored, err := svc.Get(ctx, p.ID, "p", "demo")
			if err != nil || stored.Status != StatusStale {
				t.Fatalf("stored status = %s err=%v, want stale", stored.Status, err)
			}
		})
	}
}

// TestApproveBlocksOpenConflictWithoutStaling keeps a conflict a blocking
// check: the proposal stays proposed and approves once the conflict is
// dismissed, with no new analyze.
func TestApproveBlocksOpenConflictWithoutStaling(t *testing.T) {
	ctx := context.Background()
	repo, search := newSkillPromotionFixture(t)
	p := proposedSkillProposal(t, repo, search)
	j := seedConflict(t, repo)
	svc := Service{Repo: repo}
	if _, err := svc.Approve(ctx, p.ID, "p", "demo"); err == nil || !strings.Contains(err.Error(), "unresolved memory conflict") {
		t.Fatalf("approve err = %v, want conflict block", err)
	}
	if stored, err := svc.Get(ctx, p.ID, "p", "demo"); err != nil || stored.Status != StatusProposed {
		t.Fatalf("status after block = %s err=%v, want proposed", stored.Status, err)
	}
	if _, _, err := repo.DismissConflict(ctx, j.ID, "p", "demo", "Different stages of the workflow.", "operator"); err != nil {
		t.Fatal(err)
	}
	approved, err := svc.Approve(ctx, p.ID, "p", "demo")
	if err != nil || approved.Status != StatusApproved {
		t.Fatalf("approve after dismiss = %s err=%v", approved.Status, err)
	}
}

func TestApproveWithCurrentEvidenceIsIdempotent(t *testing.T) {
	ctx := context.Background()
	repo, search := newSkillPromotionFixture(t)
	p := proposedSkillProposal(t, repo, search)
	svc := Service{Repo: repo}
	for i := range 2 {
		approved, err := svc.Approve(ctx, p.ID, "p", "demo")
		if err != nil || approved.Status != StatusApproved {
			t.Fatalf("approve #%d = %s err=%v", i+1, approved.Status, err)
		}
	}
}

func TestRuleRevisionPromotionEnforcesEffectiveVersion(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "context.sqlite")
	repo, err := contextstore.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	search := t.TempDir()
	writeTeam(t, search)
	control := contextstore.ContextItem{
		ID:        "pattern",
		Kind:      contextstore.ContextPattern,
		Content:   "Generate code then run two verification commands",
		Scope:     contextstore.Scope{ProjectID: "p", TeamID: "demo"},
		Lifecycle: contextstore.LifecycleConfirmed,
		Metadata:  map[string]string{"memory_lifetime": "persistent"},
	}
	appendEligible(t, repo, control)

	scope := contextstore.Scope{ProjectID: "p", TeamID: "demo"}
	pendingRev, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey: "rule.promote",
		Kind:    contextstore.ContextPattern,
		Content: "Pending rule revision draft",
		Scope:   scope,
		Source:  contextstore.SourceRef{Type: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewedAt := time.Now().UTC()
	approvedRev, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:              "rule.promote",
		SupersedesRevisionID: pendingRev.RevisionID,
		Kind:                 contextstore.ContextPattern,
		Content:              "Approved rule revision step one then step two",
		Scope:                scope,
		Source:               contextstore.SourceRef{Type: "review"},
		ReviewStatus:         contextstore.RuleReviewApproved,
		ReviewedBy:           "maintainer",
		ReviewedAt:           &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pending revision must refuse observation ingestion because it does not exist in context_items.
	if _, err := repo.ApplyExperienceObservation(ctx, contextstore.ExperienceObservation{
		IdempotencyKey:       pendingRev.RevisionID + "-obs",
		ContextItemID:        pendingRev.RevisionID,
		PolicyVersion:        "memory-policy-v1",
		ProjectID:            "p",
		TaskID:               "task-1",
		ObservedAt:           time.Now().UTC(),
		AppliedDelta:         1,
		VerifiedSupportDelta: 1,
		PositiveWeight:       1,
		StrongEvidence:       true,
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ApplyExperienceObservation(pending) err = %v, want sql.ErrNoRows", err)
	}

	// Seed strong experience aggregates for both pending and approved revisions.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	nowMs := time.Now().UTC().UnixMilli()
	for _, rev := range []contextstore.RuleRevision{pendingRev, approvedRev} {
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO experience_aggregates(context_item_id, policy_version, positive_weight, negative_weight, exposure_count, consulted_count, applied_count, rejected_count, verified_support_count, causal_failure_count, independent_task_count, independent_project_count, utility_lower_bound, last_observed_at, revision, last_strong_evidence_at) VALUES(?, 'memory-policy-v1', 5, 0, 5, 5, 5, 0, 5, 0, 5, 1, 0.9, ?, 5, ?)`, rev.RevisionID, nowMs, nowMs); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// While approvedRev is effective, EligibleSources includes control + approvedRev, NEVER pendingRev.
	eligible, _, err := EligibleSources(ctx, repo, EligibilityOptions{ProjectID: "p", TeamID: "demo", PolicyVersion: "memory-policy-v1"}, agent.DefaultMemoryLearningPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 2 || eligible[0].Item.ID != "pattern" || eligible[1].Item.ID != approvedRev.RevisionID {
		t.Fatalf("EligibleSources (approved effective) = %+v, want [pattern, %s]", eligible, approvedRev.RevisionID)
	}

	// Supersede approvedRev with a newer approved revision and simulate mirror lag.
	reviewedAt2 := reviewedAt.Add(time.Minute)
	if _, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:              "rule.promote",
		SupersedesRevisionID: approvedRev.RevisionID,
		Kind:                 contextstore.ContextPattern,
		Content:              "Replacement approved rule revision",
		Scope:                scope,
		Source:               contextstore.SourceRef{Type: "review"},
		ReviewStatus:         contextstore.RuleReviewApproved,
		ReviewedBy:           "maintainer",
		ReviewedAt:           &reviewedAt2,
	}); err != nil {
		t.Fatal(err)
	}
	rawDB, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `UPDATE context_items SET superseded_by=NULL WHERE id=?`, approvedRev.RevisionID); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Even with lagged context_items.superseded_by, EligibleSources excludes both pending and superseded revisions.
	eligible, _, err = EligibleSources(ctx, repo, EligibilityOptions{ProjectID: "p", TeamID: "demo", PolicyVersion: "memory-policy-v1"}, agent.DefaultMemoryLearningPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 1 || eligible[0].Item.ID != "pattern" {
		t.Fatalf("EligibleSources (after supersede + lag) = %+v, want only pattern control", eligible)
	}

	// Analyzer must only propose from the confirmed control.
	controlProposal := proposedSkillProposal(t, repo, search)
	if len(controlProposal.Sources) != 1 || controlProposal.Sources[0].ContextItemID != "pattern" {
		t.Fatalf("control proposal sources = %+v, want pattern", controlProposal.Sources)
	}

	// Forge proposals citing pending/superseded rule revisions and a mismatched content hash.
	svc := Service{Repo: repo}
	registry := team.NewTeamRegistry([]string{search})
	for _, tc := range []struct {
		name     string
		sourceID string
		hash     string
		skill    string
		status   contextstore.PromotionStatus
	}{
		{name: "pending revision proposed", sourceID: pendingRev.RevisionID, hash: pendingRev.ContentHash, skill: "forged-pending", status: contextstore.PromotionStatusProposed},
		{name: "superseded revision proposed (lagged mirror)", sourceID: approvedRev.RevisionID, hash: approvedRev.ContentHash, skill: "forged-superseded", status: contextstore.PromotionStatusProposed},
		{name: "superseded revision approved apply (lagged mirror)", sourceID: approvedRev.RevisionID, hash: approvedRev.ContentHash, skill: "forged-apply", status: contextstore.PromotionStatusApproved},
		{name: "mismatched hash control", sourceID: "pattern", hash: "wrong-hash", skill: "forged-hash", status: contextstore.PromotionStatusProposed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft := "---\nname: " + tc.skill + "\ndescription: Forged draft.\n---\n1. Step one.\n2. Step two."
			forged := contextstore.PromotionProposal{
				ProjectID:     "p",
				TeamID:        "demo",
				Type:          contextstore.PromotionTypeSkill,
				TargetPath:    TargetPathForSkill(tc.skill),
				Draft:         draft,
				DraftHash:     contextstore.HashPromotionContent(draft),
				PolicyVersion: "memory-policy-v1",
				Status:        contextstore.PromotionStatusProposed,
				Sources: []contextstore.PromotionSourceSnapshot{
					{ContextItemID: tc.sourceID, ContentHash: tc.hash, AggregateRevision: 3},
				},
			}
			forged.ID = contextstore.PromotionProposalID(forged)
			if _, _, err := repo.CreatePromotion(ctx, forged, contextstore.PromotionOutboxEvent{
				IdempotencyKey: forged.ID + ":created", EventType: "memory_promotion_proposed", Payload: []byte(`{}`),
			}); err != nil {
				t.Fatal(err)
			}
			if tc.status == contextstore.PromotionStatusApproved {
				rawDB, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := rawDB.ExecContext(ctx, `UPDATE promotion_proposals SET status='approved' WHERE id=?`, forged.ID); err != nil {
					_ = rawDB.Close()
					t.Fatal(err)
				}
				if err := rawDB.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.status == contextstore.PromotionStatusProposed {
				got, err := svc.Approve(ctx, forged.ID, "p", "demo")
				if err == nil || !strings.Contains(err.Error(), "evidence is stale") || got.Status != StatusStale {
					t.Fatalf("forged Approve = %+v err=%v, want stale evidence error", got, err)
				}
			} else {
				res, err := svc.Apply(ctx, forged.ID, "p", "demo", registry)
				if err == nil || !strings.Contains(err.Error(), "evidence is stale") || res.Proposal.Status != StatusStale {
					t.Fatalf("forged Apply = %+v err=%v, want stale evidence error", res, err)
				}
			}
			if _, statErr := os.Stat(filepath.Join(search, "demo", "skills", tc.skill, "SKILL.md")); !os.IsNotExist(statErr) {
				t.Fatalf("forged proposal wrote skill file: %v", statErr)
			}
		})
	}

	// Valid control proposal still approves and applies cleanly.
	approved, err := svc.Approve(ctx, controlProposal.ID, "p", "demo")
	if err != nil || approved.Status != StatusApproved {
		t.Fatalf("control Approve = %+v err=%v", approved, err)
	}
	applied, err := svc.Apply(ctx, controlProposal.ID, "p", "demo", registry)
	if err != nil || applied.Proposal.Status != StatusApplied {
		t.Fatalf("control Apply = %+v err=%v", applied, err)
	}
}
