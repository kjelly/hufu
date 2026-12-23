package context

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRuleRevisionsUpgradeAndPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "context.sqlite")

	// Create a real populated v13 store by opening at latest, seeding legacy
	// context data, then removing migration 14 and its table.
	repo, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := ContextItem{
		ID:        "legacy-ltm",
		Kind:      ContextConvention,
		Content:   "Always run unit tests before commit",
		Scope:     Scope{ProjectID: "proj-a", TeamID: "team-a"},
		Lifecycle: LifecycleConfirmed,
		Metadata:  map[string]string{"memory_lifetime": "persistent"},
	}
	if err := repo.Append(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS canonical_rule_revisions_no_update; DROP TRIGGER IF EXISTS canonical_rule_revisions_no_delete; DROP TABLE IF EXISTS canonical_rule_revisions; DELETE FROM schema_migrations WHERE version >= 14;`); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	// Pre-upgrade read-only open must fail closed without mutating files.
	beforeBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeNames := directoryNames(t, dir)
	roOld, err := OpenSQLiteReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roOld.GetRuleRevisionScoped(ctx, "rev-missing", ScopedReadOptions{Scope: Scope{ProjectID: "proj-a"}}); !errors.Is(err, ErrRuleRevisionsUnavailable) {
		t.Fatalf("old store GetRuleRevisionScoped err = %v, want ErrRuleRevisionsUnavailable", err)
	}
	if _, err := roOld.ListRuleRevisions(ctx, "rule.tests", RuleRevisionHistoryOptions{Scope: Scope{ProjectID: "proj-a"}}); !errors.Is(err, ErrRuleRevisionsUnavailable) {
		t.Fatalf("old store ListRuleRevisions err = %v, want ErrRuleRevisionsUnavailable", err)
	}
	if err := roOld.Close(); err != nil {
		t.Fatal(err)
	}
	afterOldBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterOldBytes) || !slices.Equal(beforeNames, directoryNames(t, dir)) {
		t.Fatal("read-only open of v13 store modified database or directory entries")
	}

	// Writable open creates a backup and upgrades to v14.
	repo, err = OpenSQLite(path)
	if err != nil {
		t.Fatalf("upgrade to v14 failed: %v", err)
	}
	backups, err := filepath.Glob(path + ".bak-*")
	if err != nil || len(backups) == 0 {
		t.Fatalf("expected backup file before migrating populated v13 DB, got %v err=%v", backups, err)
	}
	if got := repo.SchemaVersion(); got != 14 {
		t.Fatalf("schema version = %d, want 14", got)
	}
	revBefore, err := repo.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}

	validFrom := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	validUntil := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	expiresAt := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	secret := "sk-1234567890abcdef1234567890abcdef"
	scope := Scope{ProjectID: "proj-a", TeamID: "team-a", AgentID: "agent-a"}
	rev1, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:    "rule.tests",
		Kind:       ContextConvention,
		Content:    "Run checks with api_key=" + secret,
		Scope:      scope,
		Source:     SourceRef{Type: "manual", Ref: "ticket-1", Path: "docs/rules.md"},
		Evidence:   []EvidenceRef{{ItemID: "legacy-ltm", Type: "memory", Ref: "receipt-1"}},
		ValidFrom:  &validFrom,
		ValidUntil: &validUntil,
		ExpiresAt:  &expiresAt,
	})
	if err != nil {
		t.Fatalf("append rev1: %v", err)
	}
	if !strings.HasPrefix(rev1.RevisionID, "rev-") || rev1.Ordinal != 1 || rev1.ReviewStatus != RuleReviewPending || rev1.SupersedesRevisionID != "" {
		t.Fatalf("unexpected rev1: %+v", rev1)
	}
	if strings.Contains(rev1.Content, secret) {
		t.Fatalf("rev1 content leaked unredacted secret: %q", rev1.Content)
	}

	reviewedAt := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	rev2, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.tests",
		SupersedesRevisionID: rev1.RevisionID,
		Kind:                 ContextConvention,
		Content:              "Run unit and race tests before commit",
		Scope:                scope,
		Source:               SourceRef{Type: "review", Ref: "pr-42"},
		Evidence:             []EvidenceRef{{ItemID: "legacy-ltm", Type: "memory", Ref: "receipt-2"}},
		ValidFrom:            &validFrom,
		ValidUntil:           &validUntil,
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           "maintainer",
		ReviewedAt:           &reviewedAt,
	})
	if err != nil {
		t.Fatalf("append rev2: %v", err)
	}
	if rev2.Ordinal != 2 || rev2.SupersedesRevisionID != rev1.RevisionID || rev2.ReviewStatus != RuleReviewApproved || rev2.ReviewedBy != "maintainer" {
		t.Fatalf("unexpected rev2: %+v", rev2)
	}

	revAfter, err := repo.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if revAfter != revBefore+2 {
		t.Fatalf("repository Revision = %d, want %d", revAfter, revBefore+2)
	}

	// Verify ordered audit events contain opaque IDs/hashes/status only.
	rows, err := repo.db.QueryContext(ctx, `SELECT event_type, item_id, payload_json FROM context_events WHERE event_type='rule_revision_append' ORDER BY sequence ASC`)
	if err != nil {
		t.Fatal(err)
	}
	type eventRow struct {
		eventType string
		itemID    string
		payload   string
	}
	var events []eventRow
	for rows.Next() {
		var er eventRow
		if err := rows.Scan(&er.eventType, &er.itemID, &er.payload); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		events = append(events, er)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].itemID != rev1.RevisionID || events[1].itemID != rev2.RevisionID {
		t.Fatalf("unexpected rule_revision_append events: %+v", events)
	}
	for i, want := range []RuleRevision{rev1, rev2} {
		raw := events[i].payload
		if strings.Contains(raw, secret) || strings.Contains(raw, want.Content) || strings.Contains(raw, "content\"") || strings.Contains(raw, "docs/rules.md") || strings.Contains(raw, "receipt-") {
			t.Fatalf("event %d payload leaked non-opaque field: %s", i, raw)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatal(err)
		}
		if payload["revision_id"] != want.RevisionID || payload["content_hash"] != want.ContentHash || payload["review_status"] != string(want.ReviewStatus) || payload["rule_key"] != want.RuleKey {
			t.Fatalf("event %d payload mismatch: %v", i, payload)
		}
	}

	// Verify legacy tables are untouched.
	var itemCount, ftsCount int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM context_items`).Scan(&itemCount); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM context_items_fts`).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if itemCount != 1 || ftsCount != 1 {
		t.Fatalf("expected only legacy item in context_items/FTS, got items=%d fts=%d", itemCount, ftsCount)
	}

	// Append-only triggers block UPDATE and DELETE directly in SQLite.
	if _, err := repo.db.ExecContext(ctx, `UPDATE canonical_rule_revisions SET review_status='rejected' WHERE revision_id=?`, rev1.RevisionID); err == nil {
		t.Fatal("expected UPDATE trigger to abort modification of canonical_rule_revisions")
	}
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM canonical_rule_revisions WHERE revision_id=?`, rev1.RevisionID); err == nil {
		t.Fatal("expected DELETE trigger to abort deletion from canonical_rule_revisions")
	}
	// Duplicate/overwrite attempt via AppendRuleRevision fails.
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey:              "rule.tests",
		SupersedesRevisionID: rev1.RevisionID,
		Kind:                 ContextConvention,
		Content:              "duplicate attempt",
		Scope:                scope,
		Source:               SourceRef{Type: "manual"},
	}); !errors.Is(err, ErrRuleRevisionConflict) {
		t.Fatalf("duplicate supersede err = %v, want ErrRuleRevisionConflict", err)
	}

	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen read-only and verify legacy item, both snapshots, metadata-only
	// reads, and denied scope reads.
	ro, err := OpenSQLiteReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	gotLegacy, err := ro.GetScoped(ctx, legacy.ID, ScopedReadOptions{Scope: Scope{ProjectID: "proj-a", TeamID: "team-a"}, IncludeContent: true})
	if err != nil || gotLegacy.Content != legacy.Content {
		t.Fatalf("legacy item after upgrade = %+v err=%v", gotLegacy, err)
	}

	metaOnly, err := ro.GetRuleRevisionScoped(ctx, rev1.RevisionID, ScopedReadOptions{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if metaOnly.Content != "" || metaOnly.ContentHash != rev1.ContentHash || metaOnly.ReviewStatus != RuleReviewPending {
		t.Fatalf("unexpected metadata-only revision: %+v", metaOnly)
	}
	withContent, err := ro.GetRuleRevisionScoped(ctx, rev1.RevisionID, ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || withContent.Content != rev1.Content || !withContent.ValidFrom.Equal(validFrom) || !withContent.ValidUntil.Equal(validUntil) || !withContent.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("withContent mismatch: %+v err=%v", withContent, err)
	}
	history, err := ro.ListRuleRevisions(ctx, "rule.tests", RuleRevisionHistoryOptions{Scope: scope, IncludeContent: true})
	if err != nil || len(history) != 2 || history[0].RevisionID != rev1.RevisionID || history[1].RevisionID != rev2.RevisionID {
		t.Fatalf("history mismatch: %+v err=%v", history, err)
	}
	historyMeta, err := ro.ListRuleRevisions(ctx, "rule.tests", RuleRevisionHistoryOptions{Scope: scope})
	if err != nil || len(historyMeta) != 2 || historyMeta[0].Content != "" || historyMeta[1].Content != "" {
		t.Fatalf("history metadata-only leaked content: %+v err=%v", historyMeta, err)
	}
	allAgentsHistory, err := ro.ListRuleRevisions(ctx, "rule.tests", RuleRevisionHistoryOptions{Scope: Scope{ProjectID: "proj-a", TeamID: "team-a"}, AllAgents: true})
	if err != nil || len(allAgentsHistory) != 2 {
		t.Fatalf("all-agents history mismatch: %+v err=%v", allAgentsHistory, err)
	}

	for name, deniedScope := range map[string]Scope{
		"wrong project": {ProjectID: "proj-other", TeamID: "team-a", AgentID: "agent-a"},
		"wrong team":    {ProjectID: "proj-a", TeamID: "team-other", AgentID: "agent-a"},
		"missing agent": {ProjectID: "proj-a", TeamID: "team-a"},
		"wrong agent":   {ProjectID: "proj-a", TeamID: "team-a", AgentID: "agent-other"},
	} {
		t.Run("denied "+name, func(t *testing.T) {
			if _, err := ro.GetRuleRevisionScoped(ctx, rev1.RevisionID, ScopedReadOptions{Scope: deniedScope}); !errors.Is(err, ErrReadScopeDenied) {
				t.Fatalf("GetRuleRevisionScoped err = %v, want ErrReadScopeDenied", err)
			}
			got, err := ro.ListRuleRevisions(ctx, "rule.tests", RuleRevisionHistoryOptions{Scope: deniedScope})
			if name == "wrong project" {
				// ListRuleRevisions stays project-local and does not probe other projects.
				if err != nil || len(got) != 0 {
					t.Fatalf("wrong project ListRuleRevisions = %+v err=%v, want empty nil", got, err)
				}
				return
			}
			if !errors.Is(err, ErrReadScopeDenied) {
				t.Fatalf("ListRuleRevisions err = %v, want ErrReadScopeDenied", err)
			}
		})
	}
	if _, err := ro.GetRuleRevisionScoped(ctx, "rev-does-not-exist", ScopedReadOptions{Scope: scope}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing revision err = %v, want sql.ErrNoRows", err)
	}
}

func TestRuleRevisionsRejectInvalidWritesAndLeaveNoPartialState(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLite(filepath.Join(t.TempDir(), "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	scopeA := Scope{ProjectID: "proj-a", TeamID: "team-a"}
	head, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.a",
		Kind:    ContextConvention,
		Content: "Initial rule in proj-a",
		Scope:   scopeA,
		Source:  SourceRef{Type: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	otherHead, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.other",
		Kind:    ContextConvention,
		Content: "Unrelated rule chain",
		Scope:   scopeA,
		Source:  SourceRef{Type: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	t0 := t1.Add(-time.Hour)
	now := time.Now().UTC()

	cases := []struct {
		name    string
		input   AppendRuleRevisionInput
		wantErr error
	}{
		{
			name:    "new chain with non-empty predecessor",
			input:   AppendRuleRevisionInput{RuleKey: "rule.new", SupersedesRevisionID: head.RevisionID, Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}},
			wantErr: ErrRuleRevisionConflict,
		},
		{
			name:    "cross project foreign predecessor",
			input:   AppendRuleRevisionInput{RuleKey: "rule.a", SupersedesRevisionID: head.RevisionID, Kind: ContextConvention, Content: "x", Scope: Scope{ProjectID: "proj-b", TeamID: "team-a"}, Source: SourceRef{Type: "manual"}},
			wantErr: ErrRuleRevisionConflict,
		},
		{
			name:    "missing predecessor on existing chain",
			input:   AppendRuleRevisionInput{RuleKey: "rule.a", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}},
			wantErr: ErrRuleRevisionConflict,
		},
		{
			name:    "foreign rule predecessor on existing chain",
			input:   AppendRuleRevisionInput{RuleKey: "rule.a", SupersedesRevisionID: otherHead.RevisionID, Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}},
			wantErr: ErrRuleRevisionConflict,
		},
		{
			name:    "unknown predecessor on existing chain",
			input:   AppendRuleRevisionInput{RuleKey: "rule.a", SupersedesRevisionID: "rev-missing", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}},
			wantErr: ErrRuleRevisionConflict,
		},
		{
			name:    "scope mismatch on existing chain",
			input:   AppendRuleRevisionInput{RuleKey: "rule.a", SupersedesRevisionID: head.RevisionID, Kind: ContextConvention, Content: "x", Scope: Scope{ProjectID: "proj-a", TeamID: "team-b"}, Source: SourceRef{Type: "manual"}},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "invalid valid_from and valid_until interval",
			input:   AppendRuleRevisionInput{RuleKey: "rule.badtime", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}, ValidFrom: &t1, ValidUntil: &t0},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "invalid valid_from and expires_at interval",
			input:   AppendRuleRevisionInput{RuleKey: "rule.badexp", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}, ValidFrom: &t1, ExpiresAt: &t1},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "pending with reviewer",
			input:   AppendRuleRevisionInput{RuleKey: "rule.badreview", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}, ReviewStatus: RuleReviewPending, ReviewedBy: "bob"},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "approved without reviewer or timestamp",
			input:   AppendRuleRevisionInput{RuleKey: "rule.badreview2", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}, ReviewStatus: RuleReviewApproved},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "rejected without timestamp",
			input:   AppendRuleRevisionInput{RuleKey: "rule.badreview3", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}, ReviewStatus: RuleReviewRejected, ReviewedBy: "bob"},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "invalid review status",
			input:   AppendRuleRevisionInput{RuleKey: "rule.badreview4", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}, ReviewStatus: RuleReviewStatus("auto"), ReviewedBy: "bob", ReviewedAt: &now},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "missing source type",
			input:   AppendRuleRevisionInput{RuleKey: "rule.nosrc", Kind: ContextConvention, Content: "x", Scope: scopeA},
			wantErr: ErrInvalidRuleRevision,
		},
		{
			name:    "malformed evidence ref",
			input:   AppendRuleRevisionInput{RuleKey: "rule.badev", Kind: ContextConvention, Content: "x", Scope: scopeA, Source: SourceRef{Type: "manual"}, Evidence: []EvidenceRef{{Type: "memory"}}},
			wantErr: ErrInvalidRuleRevision,
		},
	}

	revBefore, err := repo.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := repo.AppendRuleRevision(ctx, tc.input); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	// Stale predecessor after advancing head.
	head2, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.a", SupersedesRevisionID: head.RevisionID, Kind: ContextConvention, Content: "Second rule", Scope: scopeA, Source: SourceRef{Type: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.a", SupersedesRevisionID: head.RevisionID, Kind: ContextConvention, Content: "Stale branch", Scope: scopeA, Source: SourceRef{Type: "manual"},
	}); !errors.Is(err, ErrRuleRevisionConflict) {
		t.Fatalf("stale predecessor err = %v, want ErrRuleRevisionConflict", err)
	}

	// Force context_events insert failure to verify rollback leaves neither row nor sequence bump.
	if _, err := repo.db.ExecContext(ctx, `CREATE TRIGGER fail_rule_event BEFORE INSERT ON context_events WHEN NEW.event_type='rule_revision_append' BEGIN SELECT RAISE(ABORT, 'forced event failure'); END;`); err != nil {
		t.Fatal(err)
	}
	revBeforeFail, err := repo.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.a", SupersedesRevisionID: head2.RevisionID, Kind: ContextConvention, Content: "Must roll back", Scope: scopeA, Source: SourceRef{Type: "manual"},
	}); err == nil || !strings.Contains(err.Error(), "forced event failure") {
		t.Fatalf("expected forced event failure, got %v", err)
	}
	revAfterFail, err := repo.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if revAfterFail != revBeforeFail || revBeforeFail != revBefore+1 {
		t.Fatalf("Revision moved across failed writes: before=%d beforeFail=%d afterFail=%d", revBefore, revBeforeFail, revAfterFail)
	}
	history, err := repo.ListRuleRevisions(ctx, "rule.a", RuleRevisionHistoryOptions{Scope: scopeA})
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[1].RevisionID != head2.RevisionID {
		t.Fatalf("history corrupted after rollback: %+v", history)
	}
}

func TestRuleRevisionsConcurrentWritersSerializeOnHead(t *testing.T) {
	ctx := context.Background()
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

	scope := Scope{ProjectID: "proj-race"}
	head, err := w1.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.race", Kind: ContextConvention, Content: "v1", Scope: scope, Source: SourceRef{Type: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, writer := range []*SQLiteRepository{w1, w2} {
		wg.Add(1)
		go func(idx int, r *SQLiteRepository) {
			defer wg.Done()
			<-start
			_, errs[idx] = r.AppendRuleRevision(ctx, AppendRuleRevisionInput{
				RuleKey: "rule.race", SupersedesRevisionID: head.RevisionID, Kind: ContextConvention, Content: "race candidate " + string(rune('a'+idx)), Scope: scope, Source: SourceRef{Type: "manual"},
			})
		}(i, writer)
	}
	close(start)
	wg.Wait()

	successes := 0
	conflicts := 0
	for _, e := range errs {
		switch {
		case e == nil:
			successes++
		case errors.Is(e, ErrRuleRevisionConflict):
			conflicts++
		default:
			t.Fatalf("unexpected concurrent error: %v", e)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent race outcomes = successes:%d conflicts:%d errs:%v", successes, conflicts, errs)
	}
	history, err := w1.ListRuleRevisions(ctx, "rule.race", RuleRevisionHistoryOptions{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].Ordinal != 1 || history[1].Ordinal != 2 || history[1].SupersedesRevisionID != head.RevisionID {
		t.Fatalf("expected linear history of length 2, got %+v", history)
	}
}

func TestRuleRevisionsStayInactiveAcrossContextReadsAndConfirmation(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLite(filepath.Join(t.TempDir(), "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	scope := Scope{ProjectID: "proj-inactive", TeamID: "team-a"}
	control := ContextItem{
		ID:        "ctx-control",
		Kind:      ContextConvention,
		Content:   "alpha_control_only confirmed persistent rule",
		Scope:     scope,
		Lifecycle: LifecycleConfirmed,
		Metadata:  map[string]string{"memory_lifetime": "persistent"},
	}
	if err := repo.Append(ctx, control); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.inactive", Kind: ContextConvention, Content: "beta_revision_only pending draft", Scope: scope, Source: SourceRef{Type: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewedAt := time.Now().UTC()
	approved, err := repo.AppendRuleRevision(ctx, AppendRuleRevisionInput{
		RuleKey: "rule.inactive", SupersedesRevisionID: pending.RevisionID, Kind: ContextConvention, Content: "beta_revision_only approved draft", Scope: scope, Source: SourceRef{Type: "review"}, ReviewStatus: RuleReviewApproved, ReviewedBy: "reviewer", ReviewedAt: &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Generic reads must never return rule revisions.
	for _, revID := range []string{pending.RevisionID, approved.RevisionID} {
		if _, err := repo.Get(ctx, revID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("Get(%s) err = %v, want sql.ErrNoRows", revID, err)
		}
		if err := repo.ConfirmCandidates(ctx, []string{revID}, CandidateBinding{Evidence: EvidenceRef{Type: "receipt", Ref: "r1"}}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("ConfirmCandidates(%s) err = %v, want sql.ErrNoRows", revID, err)
		}
	}
	queried, err := repo.Query(ctx, RepositoryQuery{Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true, IncludeSuperseded: true, IncludeExpired: true})
	if err != nil || len(queried) != 1 || queried[0].ID != control.ID {
		t.Fatalf("Query = %+v err=%v, want only control", queried, err)
	}
	var iterated []string
	if err := repo.Iterate(ctx, RepositoryQuery{Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true, IncludeSuperseded: true, IncludeExpired: true}, func(it ContextItem) error {
		iterated = append(iterated, it.ID)
		return nil
	}); err != nil || len(iterated) != 1 || iterated[0] != control.ID {
		t.Fatalf("Iterate = %v err=%v, want only control", iterated, err)
	}
	exact, err := repo.SearchExact(ctx, SearchRequest{Query: "beta_revision_only", Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true})
	if err != nil || len(exact) != 0 {
		t.Fatalf("SearchExact leaked revision: %+v err=%v", exact, err)
	}
	lexical, err := repo.SearchLexical(ctx, SearchRequest{Query: "beta_revision_only", Scope: scope, Visibility: VisibilitySubtree, IncludeCandidates: true})
	if err != nil || len(lexical) != 0 {
		t.Fatalf("SearchLexical leaked revision: %+v err=%v", lexical, err)
	}
	proj, err := repo.QuerySharedPersistentProjection(ctx, scope)
	if err != nil || len(proj) != 1 || proj[0].ID != control.ID {
		t.Fatalf("QuerySharedPersistentProjection = %+v err=%v, want only control", proj, err)
	}
}
