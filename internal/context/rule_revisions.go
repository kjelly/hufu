package context

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrRuleRevisionsUnavailable reports a read-only store that predates the
	// canonical rule revisions table (migration 14).
	ErrRuleRevisionsUnavailable = errors.New("canonical rule revisions are unavailable until the context store is upgraded")
	// ErrInvalidRuleRevision reports malformed or scope-mismatched revision input.
	ErrInvalidRuleRevision = errors.New("invalid canonical rule revision")
	// ErrRuleRevisionConflict reports a stale, missing, foreign, self, or
	// duplicate predecessor link for a rule chain.
	ErrRuleRevisionConflict = errors.New("canonical rule revision conflict")
)

// RuleReviewStatus records the auditable review state of a rule revision.
// Only the latest approved revision for a (project_id, rule_key) chain within
// its validity window is effective on read, search, recall, and promotion paths.
type RuleReviewStatus string

const (
	RuleReviewPending  RuleReviewStatus = "pending"
	RuleReviewApproved RuleReviewStatus = "approved"
	RuleReviewRejected RuleReviewStatus = "rejected"
)

// RuleRevision is an immutable, append-only canonical rule snapshot.
// RevisionID is distinct from ContextItem.ID, ContentHash, and repository Revision.
type RuleRevision struct {
	RevisionID           string           `json:"revision_id"`
	RuleKey              string           `json:"rule_key"`
	Ordinal              int64            `json:"ordinal"`
	SupersedesRevisionID string           `json:"supersedes_revision_id,omitempty"`
	Kind                 ContextKind      `json:"kind"`
	Content              string           `json:"content,omitempty"`
	ContentHash          string           `json:"content_hash"`
	Scope                Scope            `json:"scope"`
	Source               SourceRef        `json:"source"`
	Evidence             []EvidenceRef    `json:"evidence,omitempty"`
	ValidFrom            *time.Time       `json:"valid_from,omitempty"`
	ValidUntil           *time.Time       `json:"valid_until,omitempty"`
	ExpiresAt            *time.Time       `json:"expires_at,omitempty"`
	ReviewStatus         RuleReviewStatus `json:"review_status"`
	ReviewedBy           string           `json:"reviewed_by,omitempty"`
	ReviewedAt           *time.Time       `json:"reviewed_at,omitempty"`
	CreatedAt            time.Time        `json:"created_at"`
}

// AppendRuleRevisionInput specifies a new immutable revision snapshot to append
// to a project-local linear rule chain.
type AppendRuleRevisionInput struct {
	RuleKey              string
	SupersedesRevisionID string
	Kind                 ContextKind
	Content              string
	Scope                Scope
	Source               SourceRef
	Evidence             []EvidenceRef
	ValidFrom            *time.Time
	ValidUntil           *time.Time
	ExpiresAt            *time.Time
	ReviewStatus         RuleReviewStatus
	ReviewedBy           string
	ReviewedAt           *time.Time
}

// RuleRevisionHistoryOptions scopes and bounds history reads for one rule key.
type RuleRevisionHistoryOptions struct {
	Scope          Scope
	AllAgents      bool
	IncludeContent bool
	Limit          int
}

const ruleRevisionColumns = `revision_id,project_id,rule_key,ordinal,supersedes_revision_id,team_id,session_id,branch_id,agent_id,task_id,attempt_id,kind,content,content_hash,source_json,evidence_json,valid_from,valid_until,expires_at,review_status,reviewed_by,reviewed_at,created_at`

const ruleRevisionColumnsWithoutContent = `revision_id,project_id,rule_key,ordinal,supersedes_revision_id,team_id,session_id,branch_id,agent_id,task_id,attempt_id,kind,'' AS content,content_hash,source_json,evidence_json,valid_from,valid_until,expires_at,review_status,reviewed_by,reviewed_at,created_at`

func trimScope(s Scope) Scope {
	return Scope{
		ProjectID: strings.TrimSpace(s.ProjectID),
		TeamID:    strings.TrimSpace(s.TeamID),
		SessionID: strings.TrimSpace(s.SessionID),
		BranchID:  strings.TrimSpace(s.BranchID),
		AgentID:   strings.TrimSpace(s.AgentID),
		TaskID:    strings.TrimSpace(s.TaskID),
		AttemptID: strings.TrimSpace(s.AttemptID),
	}
}

func normalizeOptionalUTCMillis(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC().Truncate(time.Millisecond)
	return &v
}

func validRuleReviewStatus(status RuleReviewStatus) bool {
	switch status {
	case RuleReviewPending, RuleReviewApproved, RuleReviewRejected:
		return true
	default:
		return false
	}
}

func normalizeRuleRevisionInput(input AppendRuleRevisionInput, now time.Time) (RuleRevision, error) {
	scope := trimScope(input.Scope)
	ruleKey := strings.TrimSpace(input.RuleKey)
	kind := ContextKind(strings.TrimSpace(string(input.Kind)))
	supersedes := strings.TrimSpace(input.SupersedesRevisionID)
	if scope.ProjectID == "" {
		return RuleRevision{}, fmt.Errorf("%w: project scope is required", ErrInvalidRuleRevision)
	}
	if ruleKey == "" {
		return RuleRevision{}, fmt.Errorf("%w: rule key is required", ErrInvalidRuleRevision)
	}
	if kind == "" {
		return RuleRevision{}, fmt.Errorf("%w: kind is required", ErrInvalidRuleRevision)
	}
	content := NormalizeContent(input.Content)
	if content == "" {
		return RuleRevision{}, fmt.Errorf("%w: content is required", ErrInvalidRuleRevision)
	}
	sum := sha256.Sum256([]byte(content))
	contentHash := hex.EncodeToString(sum[:])

	source := SourceRef{
		Type: strings.TrimSpace(input.Source.Type),
		Ref:  RedactSecrets(strings.TrimSpace(input.Source.Ref)),
		Path: RedactSecrets(strings.TrimSpace(input.Source.Path)),
	}
	if source.Type == "" {
		return RuleRevision{}, fmt.Errorf("%w: source type is required", ErrInvalidRuleRevision)
	}

	evidence := make([]EvidenceRef, 0, len(input.Evidence))
	for i, ev := range input.Evidence {
		itemID := strings.TrimSpace(ev.ItemID)
		evType := strings.TrimSpace(ev.Type)
		evRef := RedactSecrets(strings.TrimSpace(ev.Ref))
		if evType == "" || (itemID == "" && evRef == "") {
			return RuleRevision{}, fmt.Errorf("%w: evidence[%d] requires type and item_id or ref", ErrInvalidRuleRevision, i)
		}
		evidence = append(evidence, EvidenceRef{ItemID: itemID, Type: evType, Ref: evRef})
	}

	validFrom := normalizeOptionalUTCMillis(input.ValidFrom)
	validUntil := normalizeOptionalUTCMillis(input.ValidUntil)
	expiresAt := normalizeOptionalUTCMillis(input.ExpiresAt)
	if validFrom != nil && validUntil != nil && !validFrom.Before(*validUntil) {
		return RuleRevision{}, fmt.Errorf("%w: valid_from must be before valid_until", ErrInvalidRuleRevision)
	}
	if validFrom != nil && expiresAt != nil && !validFrom.Before(*expiresAt) {
		return RuleRevision{}, fmt.Errorf("%w: valid_from must be before expires_at", ErrInvalidRuleRevision)
	}

	reviewStatus := RuleReviewStatus(strings.TrimSpace(string(input.ReviewStatus)))
	if reviewStatus == "" {
		reviewStatus = RuleReviewPending
	}
	if !validRuleReviewStatus(reviewStatus) {
		return RuleRevision{}, fmt.Errorf("%w: invalid review status %q", ErrInvalidRuleRevision, reviewStatus)
	}
	reviewedBy := strings.TrimSpace(input.ReviewedBy)
	reviewedAt := normalizeOptionalUTCMillis(input.ReviewedAt)
	if reviewStatus == RuleReviewPending {
		if reviewedBy != "" || reviewedAt != nil {
			return RuleRevision{}, fmt.Errorf("%w: pending revision must not include reviewer or reviewed_at", ErrInvalidRuleRevision)
		}
	} else {
		if reviewedBy == "" || reviewedAt == nil {
			return RuleRevision{}, fmt.Errorf("%w: %s revision requires reviewed_by and reviewed_at", ErrInvalidRuleRevision, reviewStatus)
		}
		reviewedBy = RedactSecrets(reviewedBy)
	}

	return RuleRevision{
		RuleKey:              ruleKey,
		SupersedesRevisionID: supersedes,
		Kind:                 kind,
		Content:              content,
		ContentHash:          contentHash,
		Scope:                scope,
		Source:               source,
		Evidence:             evidence,
		ValidFrom:            validFrom,
		ValidUntil:           validUntil,
		ExpiresAt:            expiresAt,
		ReviewStatus:         reviewStatus,
		ReviewedBy:           reviewedBy,
		ReviewedAt:           reviewedAt,
		CreatedAt:            now.UTC().Truncate(time.Millisecond),
	}, nil
}

func generateRuleRevisionID(rev RuleRevision) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("generate rule revision nonce: %w", err)
	}
	parts := []string{
		rev.Scope.ProjectID,
		rev.RuleKey,
		strconv.FormatInt(rev.Ordinal, 10),
		rev.SupersedesRevisionID,
		rev.ContentHash,
		hex.EncodeToString(nonce[:]),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "rev-" + hex.EncodeToString(sum[:12]), nil
}

func scanRuleRevision(row interface{ Scan(...any) error }) (RuleRevision, error) {
	var rev RuleRevision
	var supersedes, team, session, branch, agent, task, attempt sql.NullString
	var sourceJSON, evidenceJSON string
	var validFrom, validUntil, expiresAt, reviewedAt sql.NullInt64
	var createdAt int64
	err := row.Scan(
		&rev.RevisionID,
		&rev.Scope.ProjectID,
		&rev.RuleKey,
		&rev.Ordinal,
		&supersedes,
		&team,
		&session,
		&branch,
		&agent,
		&task,
		&attempt,
		&rev.Kind,
		&rev.Content,
		&rev.ContentHash,
		&sourceJSON,
		&evidenceJSON,
		&validFrom,
		&validUntil,
		&expiresAt,
		&rev.ReviewStatus,
		&rev.ReviewedBy,
		&reviewedAt,
		&createdAt,
	)
	if err != nil {
		return rev, err
	}
	rev.SupersedesRevisionID = supersedes.String
	rev.Scope.TeamID = team.String
	rev.Scope.SessionID = session.String
	rev.Scope.BranchID = branch.String
	rev.Scope.AgentID = agent.String
	rev.Scope.TaskID = task.String
	rev.Scope.AttemptID = attempt.String
	if validFrom.Valid {
		v := time.UnixMilli(validFrom.Int64).UTC()
		rev.ValidFrom = &v
	}
	if validUntil.Valid {
		v := time.UnixMilli(validUntil.Int64).UTC()
		rev.ValidUntil = &v
	}
	if expiresAt.Valid {
		v := time.UnixMilli(expiresAt.Int64).UTC()
		rev.ExpiresAt = &v
	}
	if reviewedAt.Valid {
		v := time.UnixMilli(reviewedAt.Int64).UTC()
		rev.ReviewedAt = &v
	}
	rev.CreatedAt = time.UnixMilli(createdAt).UTC()
	_ = json.Unmarshal([]byte(sourceJSON), &rev.Source)
	_ = json.Unmarshal([]byte(evidenceJSON), &rev.Evidence)
	return rev, nil
}

// AppendRuleRevision appends one immutable snapshot to a project-local linear
// rule chain and records an opaque audit event in the same IMMEDIATE
// transaction. Pending and rejected revisions never enter context_items, FTS,
// semantic inventories, edges, or projections. Approved revisions are
// projected into context_items and FTS as reserved rule_revision records, and
// earlier active revisions for the same (project_id, rule_key) are marked
// superseded without deleting their rows so historical replay stays intact.
func (r *SQLiteRepository) AppendRuleRevision(ctx context.Context, input AppendRuleRevisionInput) (RuleRevision, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return RuleRevision{}, ErrRuleRevisionsUnavailable
	}
	rev, err := normalizeRuleRevisionInput(input, EvaluationTime(ctx))
	if err != nil {
		return RuleRevision{}, err
	}
	return r.appendRuleRevision(ctx, rev)
}

// appendRuleRevision persists an already-normalized revision. Callers must
// supply canonical fields: re-normalizing stored revisions would redact
// placeholders a second time and change their content, hash, provenance, or
// evidence.
func (r *SQLiteRepository) appendRuleRevision(ctx context.Context, rev RuleRevision) (RuleRevision, error) {
	err := r.withBusyRetry(ctx, func() error {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		var headID string
		var headOrdinal int64
		var headScope Scope
		var team, session, branch, agent, task, attempt sql.NullString
		headErr := tx.QueryRowContext(ctx, `SELECT revision_id,ordinal,project_id,team_id,session_id,branch_id,agent_id,task_id,attempt_id FROM canonical_rule_revisions WHERE project_id=? AND rule_key=? ORDER BY ordinal DESC LIMIT 1`, rev.Scope.ProjectID, rev.RuleKey).Scan(
			&headID, &headOrdinal, &headScope.ProjectID, &team, &session, &branch, &agent, &task, &attempt,
		)
		if errors.Is(headErr, sql.ErrNoRows) {
			if rev.SupersedesRevisionID != "" {
				return fmt.Errorf("%w: new rule %q cannot supersede %q", ErrRuleRevisionConflict, rev.RuleKey, rev.SupersedesRevisionID)
			}
			rev.Ordinal = 1
		} else if headErr != nil {
			return headErr
		} else {
			headScope.TeamID = team.String
			headScope.SessionID = session.String
			headScope.BranchID = branch.String
			headScope.AgentID = agent.String
			headScope.TaskID = task.String
			headScope.AttemptID = attempt.String
			if rev.SupersedesRevisionID != headID {
				return fmt.Errorf("%w: expected predecessor %q for rule %q, got %q", ErrRuleRevisionConflict, headID, rev.RuleKey, rev.SupersedesRevisionID)
			}
			if headScope != rev.Scope {
				return fmt.Errorf("%w: rule %q scope does not match existing chain scope", ErrInvalidRuleRevision, rev.RuleKey)
			}
			rev.Ordinal = headOrdinal + 1
		}

		id, err := generateRuleRevisionID(rev)
		if err != nil {
			return err
		}
		rev.RevisionID = id

		evidenceJSON := mustJSON(rev.Evidence)
		if len(rev.Evidence) == 0 {
			evidenceJSON = "[]"
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO canonical_rule_revisions ("+ruleRevisionColumns+") VALUES ("+strings.TrimSuffix(strings.Repeat("?,", 23), ",")+")",
			rev.RevisionID,
			rev.Scope.ProjectID,
			rev.RuleKey,
			rev.Ordinal,
			nilIfEmpty(rev.SupersedesRevisionID),
			nilIfEmpty(rev.Scope.TeamID),
			nilIfEmpty(rev.Scope.SessionID),
			nilIfEmpty(rev.Scope.BranchID),
			nilIfEmpty(rev.Scope.AgentID),
			nilIfEmpty(rev.Scope.TaskID),
			nilIfEmpty(rev.Scope.AttemptID),
			rev.Kind,
			rev.Content,
			rev.ContentHash,
			mustJSON(rev.Source),
			evidenceJSON,
			millis(rev.ValidFrom),
			millis(rev.ValidUntil),
			millis(rev.ExpiresAt),
			string(rev.ReviewStatus),
			rev.ReviewedBy,
			millis(rev.ReviewedAt),
			rev.CreatedAt.UnixMilli(),
		); err != nil {
			return err
		}
		if rev.ReviewStatus == RuleReviewApproved {
			if err = projectApprovedRuleRevisionTx(ctx, tx, rev); err != nil {
				return err
			}
		}
		eventPayload := map[string]any{
			"revision_id":            rev.RevisionID,
			"rule_key":               rev.RuleKey,
			"ordinal":                rev.Ordinal,
			"supersedes_revision_id": rev.SupersedesRevisionID,
			"content_hash":           rev.ContentHash,
			"review_status":          string(rev.ReviewStatus),
		}
		if err = insertEvent(ctx, tx, "rule_revision_append", rev.RevisionID, rev.Scope, eventPayload); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return RuleRevision{}, err
	}
	return rev, nil
}

func ruleRevisionScopePredicates(scope Scope, allAgents bool, args *[]any) ([]string, error) {
	scope = trimScope(scope)
	if scope.ProjectID == "" {
		return nil, errors.New("project scope is required")
	}
	if allAgents && scope.AgentID != "" {
		return nil, errors.New("agent scope and all-agents are mutually exclusive")
	}
	where := []string{"project_id=?"}
	*args = append(*args, scope.ProjectID)
	appendField := func(col, val string) {
		if val == "" {
			where = append(where, col+" IS NULL")
		} else {
			where = append(where, "("+col+" IS NULL OR "+col+"=?)")
			*args = append(*args, val)
		}
	}
	appendField("team_id", scope.TeamID)
	if !allAgents {
		appendField("agent_id", scope.AgentID)
	}
	appendField("session_id", scope.SessionID)
	appendField("branch_id", scope.BranchID)
	appendField("task_id", scope.TaskID)
	appendField("attempt_id", scope.AttemptID)
	return where, nil
}

// GetRuleRevisionScoped reads one rule revision snapshot by ID while enforcing
// project, team, private-agent, and child scope in SQL before content hydration.
func (r *SQLiteRepository) GetRuleRevisionScoped(ctx context.Context, revisionID string, options ScopedReadOptions) (RuleRevision, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return RuleRevision{}, ErrRuleRevisionsUnavailable
	}
	args := []any{revisionID}
	scopeWhere, err := ruleRevisionScopePredicates(options.Scope, options.AllAgents, &args)
	if err != nil {
		return RuleRevision{}, err
	}
	where := append([]string{"revision_id=?"}, scopeWhere...)
	columns := ruleRevisionColumnsWithoutContent
	if options.IncludeContent {
		columns = ruleRevisionColumns
	}
	rev, err := scanRuleRevision(r.db.QueryRowContext(ctx, "SELECT "+columns+" FROM canonical_rule_revisions WHERE "+strings.Join(where, " AND "), args...))
	if !errors.Is(err, sql.ErrNoRows) {
		return rev, err
	}
	var exists int
	if existsErr := r.db.QueryRowContext(ctx, "SELECT 1 FROM canonical_rule_revisions WHERE revision_id=?", revisionID).Scan(&exists); existsErr != nil {
		return RuleRevision{}, existsErr
	}
	return RuleRevision{}, fmt.Errorf("%w: rule revision %q is outside the requested scope", ErrReadScopeDenied, revisionID)
}

// ListRuleRevisions returns ordered snapshots for one rule key within the
// caller's authorized scope. Content is omitted unless IncludeContent is true.
func (r *SQLiteRepository) ListRuleRevisions(ctx context.Context, ruleKey string, options RuleRevisionHistoryOptions) ([]RuleRevision, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return nil, ErrRuleRevisionsUnavailable
	}
	ruleKey = strings.TrimSpace(ruleKey)
	if ruleKey == "" {
		return nil, errors.New("rule key is required")
	}
	args := []any{ruleKey}
	scopeWhere, err := ruleRevisionScopePredicates(options.Scope, options.AllAgents, &args)
	if err != nil {
		return nil, err
	}
	where := append([]string{"rule_key=?"}, scopeWhere...)
	limit := options.Limit
	if limit <= 0 {
		limit = 100
	}
	args = append(args, limit)
	columns := ruleRevisionColumnsWithoutContent
	if options.IncludeContent {
		columns = ruleRevisionColumns
	}
	rows, err := r.db.QueryContext(ctx, "SELECT "+columns+" FROM canonical_rule_revisions WHERE "+strings.Join(where, " AND ")+" ORDER BY ordinal ASC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RuleRevision
	for rows.Next() {
		rev, scanErr := scanRuleRevision(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		var exists int
		existsErr := r.db.QueryRowContext(ctx, "SELECT 1 FROM canonical_rule_revisions WHERE project_id=? AND rule_key=? LIMIT 1", strings.TrimSpace(options.Scope.ProjectID), ruleKey).Scan(&exists)
		if existsErr == nil {
			return nil, fmt.Errorf("%w: rule %q is outside the requested scope", ErrReadScopeDenied, ruleKey)
		}
		if !errors.Is(existsErr, sql.ErrNoRows) {
			return nil, existsErr
		}
	}
	return out, nil
}

// effectiveRuleRevisionSQL returns the single SQL predicate enforcing that a
// context_items row belonging to canonical_rule_revisions is eligible only when
// it is the latest approved revision for its (project_id, rule_key) and lies
// within its validity and expiry window at nowMs. Non-rule context items pass
// through unchanged.
func effectiveRuleRevisionSQL(prefix string, nowMs int64, args *[]any) string {
	*args = append(*args, nowMs, nowMs, nowMs)
	return "(NOT EXISTS (SELECT 1 FROM canonical_rule_revisions rr WHERE rr.revision_id=" + prefix + "id)" +
		" OR EXISTS (SELECT 1 FROM canonical_rule_revisions rr" +
		" WHERE rr.revision_id=" + prefix + "id" +
		" AND rr.project_id=" + prefix + "project_id" +
		" AND rr.review_status='approved'" +
		" AND (rr.valid_from IS NULL OR rr.valid_from<=?)" +
		" AND (rr.valid_until IS NULL OR rr.valid_until>?)" +
		" AND (rr.expires_at IS NULL OR rr.expires_at>?)" +
		" AND NOT EXISTS (SELECT 1 FROM canonical_rule_revisions newer" +
		" WHERE newer.project_id=rr.project_id" +
		" AND newer.rule_key=rr.rule_key" +
		" AND newer.review_status='approved'" +
		" AND newer.ordinal>rr.ordinal)))"
}

// RuleRevisionContextItem converts an immutable approved RuleRevision snapshot
// into its canonical ContextItem representation. SupersededBy is left empty
// because it represents the snapshot itself, not a mutable context_items row.
func RuleRevisionContextItem(rev RuleRevision) ContextItem {
	metadata := map[string]string{
		"rule_key":         rev.RuleKey,
		"rule_revision_id": rev.RevisionID,
		"rule_ordinal":     strconv.FormatInt(rev.Ordinal, 10),
		"rule_source_type": rev.Source.Type,
	}
	if rev.Source.Ref != "" {
		metadata["rule_source_ref"] = rev.Source.Ref
	}
	if rev.Scope.SessionID == "" && rev.Scope.BranchID == "" && rev.Scope.TaskID == "" && rev.Scope.AttemptID == "" {
		metadata["memory_lifetime"] = "persistent"
		if rev.Scope.AgentID == "" {
			metadata["visibility"] = "shared"
		}
	}
	return ContextItem{
		ID:             rev.RevisionID,
		Kind:           rev.Kind,
		Content:        rev.Content,
		ContentHash:    rev.ContentHash,
		Scope:          rev.Scope,
		Authority:      AuthoritySystem,
		TrustLevel:     TrustInternal,
		Priority:       PriorityHigh,
		Confidence:     1.0,
		Source:         SourceRef{Type: SourceTypeRuleRevision, Ref: rev.RuleKey, Path: rev.Source.Path},
		Evidence:       rev.Evidence,
		Metadata:       metadata,
		CreatedAt:      rev.CreatedAt,
		UpdatedAt:      rev.CreatedAt,
		ValidFrom:      rev.ValidFrom,
		ValidUntil:     rev.ValidUntil,
		ExpiresAt:      rev.ExpiresAt,
		Lifecycle:      LifecycleConfirmed,
		EmbeddingState: "pending",
	}
}

// projectApprovedRuleRevisionTx mirrors an approved rule revision into
// context_items and FTS in the same transaction, marking any earlier active
// revisions of the same (project_id, rule_key) superseded without deleting
// historical rows.
func projectApprovedRuleRevisionTx(ctx context.Context, tx *sql.Tx, rev RuleRevision) error {
	rows, err := tx.QueryContext(ctx, `SELECT ci.id, ci.project_id, ci.team_id, ci.session_id, ci.branch_id, ci.agent_id, ci.task_id, ci.attempt_id
		FROM context_items ci
		JOIN canonical_rule_revisions rr ON rr.revision_id = ci.id
		WHERE rr.project_id = ? AND rr.rule_key = ? AND rr.ordinal < ? AND ci.superseded_by IS NULL`,
		rev.Scope.ProjectID, rev.RuleKey, rev.Ordinal,
	)
	if err != nil {
		return err
	}
	type priorRow struct {
		id    string
		scope Scope
	}
	var prior []priorRow
	for rows.Next() {
		var p priorRow
		var team, session, branch, agent, task, attempt sql.NullString
		if err = rows.Scan(&p.id, &p.scope.ProjectID, &team, &session, &branch, &agent, &task, &attempt); err != nil {
			_ = rows.Close()
			return err
		}
		p.scope.TeamID = team.String
		p.scope.SessionID = session.String
		p.scope.BranchID = branch.String
		p.scope.AgentID = agent.String
		p.scope.TaskID = task.String
		p.scope.AttemptID = attempt.String
		prior = append(prior, p)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if err = rows.Err(); err != nil {
		return err
	}

	item := RuleRevisionContextItem(rev)
	if err = insertItemRowTx(ctx, tx, item); err != nil {
		return err
	}
	if len(prior) == 0 {
		return nil
	}
	nowMs := rev.CreatedAt.UnixMilli()
	oldIDs := make([]string, 0, len(prior))
	for _, p := range prior {
		oldIDs = append(oldIDs, p.id)
		if _, err = tx.ExecContext(ctx, "UPDATE context_items SET superseded_by=?,updated_at=? WHERE id=?", rev.RevisionID, nowMs, p.id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO context_edges(from_id,relation,to_id,metadata_json,created_at) VALUES(?,?,?,?,?)", p.id, "supersedes", rev.RevisionID, "{}", nowMs); err != nil {
			return err
		}
		if err = insertEvent(ctx, tx, "supersede", p.id, p.scope, map[string]string{"superseded_by": rev.RevisionID}); err != nil {
			return err
		}
	}
	return demoteDerivedConsolidationsTx(ctx, tx, oldIDs, ReasonSourceSuperseded)
}

// HeadRuleRevision returns the highest-ordinal revision snapshot for a
// (project_id, rule_key) chain within the caller's authorized scope, including
// pending or rejected tails. Unlike ListRuleRevisions, it is not bounded by the
// oldest-100 default, and unlike EffectiveRuleRevision it returns the write
// head required for explicit conflict resubmission.
func (r *SQLiteRepository) HeadRuleRevision(ctx context.Context, ruleKey string, options ScopedReadOptions) (RuleRevision, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return RuleRevision{}, ErrRuleRevisionsUnavailable
	}
	ruleKey = strings.TrimSpace(ruleKey)
	if ruleKey == "" {
		return RuleRevision{}, errors.New("rule key is required")
	}
	args := []any{ruleKey}
	scopeWhere, err := ruleRevisionScopePredicates(options.Scope, options.AllAgents, &args)
	if err != nil {
		return RuleRevision{}, err
	}
	where := append([]string{"rule_key=?"}, scopeWhere...)
	columns := ruleRevisionColumnsWithoutContent
	if options.IncludeContent {
		columns = ruleRevisionColumns
	}
	rev, err := scanRuleRevision(r.db.QueryRowContext(ctx, "SELECT "+columns+" FROM canonical_rule_revisions WHERE "+strings.Join(where, " AND ")+" ORDER BY ordinal DESC LIMIT 1", args...))
	if !errors.Is(err, sql.ErrNoRows) {
		return rev, err
	}
	var exists int
	existsErr := r.db.QueryRowContext(ctx, "SELECT 1 FROM canonical_rule_revisions WHERE project_id=? AND rule_key=? LIMIT 1", strings.TrimSpace(options.Scope.ProjectID), ruleKey).Scan(&exists)
	if existsErr == nil {
		return RuleRevision{}, fmt.Errorf("%w: rule %q is outside the requested scope", ErrReadScopeDenied, ruleKey)
	}
	if !errors.Is(existsErr, sql.ErrNoRows) {
		return RuleRevision{}, existsErr
	}
	return RuleRevision{}, sql.ErrNoRows
}

// EffectiveRuleRevision returns the single effective revision for a
// (project_id, rule_key) chain at EvaluationTime(ctx) within the caller's
// authorized scope. It returns ErrRuleRevisionsUnavailable on pre-migration-14
// read-only stores, ErrReadScopeDenied when an effective revision exists outside
// the caller's scope, or sql.ErrNoRows when no revision is currently effective.
func (r *SQLiteRepository) EffectiveRuleRevision(ctx context.Context, ruleKey string, options ScopedReadOptions) (RuleRevision, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return RuleRevision{}, ErrRuleRevisionsUnavailable
	}
	ruleKey = strings.TrimSpace(ruleKey)
	if ruleKey == "" {
		return RuleRevision{}, errors.New("rule key is required")
	}
	nowMs := EvaluationTime(ctx).UnixMilli()
	args := []any{ruleKey, nowMs, nowMs, nowMs}
	scopeWhere, err := ruleRevisionScopePredicates(options.Scope, options.AllAgents, &args)
	if err != nil {
		return RuleRevision{}, err
	}
	where := append([]string{
		"rule_key=?",
		"review_status='approved'",
		"(valid_from IS NULL OR valid_from<=?)",
		"(valid_until IS NULL OR valid_until>?)",
		"(expires_at IS NULL OR expires_at>?)",
		"NOT EXISTS (SELECT 1 FROM canonical_rule_revisions newer WHERE newer.project_id=canonical_rule_revisions.project_id AND newer.rule_key=canonical_rule_revisions.rule_key AND newer.review_status='approved' AND newer.ordinal>canonical_rule_revisions.ordinal)",
	}, scopeWhere...)
	columns := ruleRevisionColumnsWithoutContent
	if options.IncludeContent {
		columns = ruleRevisionColumns
	}
	rev, err := scanRuleRevision(r.db.QueryRowContext(ctx, "SELECT "+columns+" FROM canonical_rule_revisions WHERE "+strings.Join(where, " AND ")+" ORDER BY ordinal DESC LIMIT 1", args...))
	if !errors.Is(err, sql.ErrNoRows) {
		return rev, err
	}
	var exists int
	existsErr := r.db.QueryRowContext(ctx, `SELECT 1 FROM canonical_rule_revisions
		WHERE project_id=? AND rule_key=? AND review_status='approved'
		AND (valid_from IS NULL OR valid_from<=?)
		AND (valid_until IS NULL OR valid_until>?)
		AND (expires_at IS NULL OR expires_at>?)
		AND NOT EXISTS (SELECT 1 FROM canonical_rule_revisions newer WHERE newer.project_id=canonical_rule_revisions.project_id AND newer.rule_key=canonical_rule_revisions.rule_key AND newer.review_status='approved' AND newer.ordinal>canonical_rule_revisions.ordinal)
		LIMIT 1`, strings.TrimSpace(options.Scope.ProjectID), ruleKey, nowMs, nowMs, nowMs).Scan(&exists)
	if existsErr == nil {
		return RuleRevision{}, fmt.Errorf("%w: rule %q is outside the requested scope", ErrReadScopeDenied, ruleKey)
	}
	if !errors.Is(existsErr, sql.ErrNoRows) {
		return RuleRevision{}, existsErr
	}
	return RuleRevision{}, sql.ErrNoRows
}

// ListEffectiveRuleRevisions returns all effective revisions within the caller's
// authorized scope at EvaluationTime(ctx), ordered deterministically by rule key,
// descending ordinal, and revision ID. Content is omitted unless IncludeContent
// is true. On pre-migration-14 read-only stores it returns ErrRuleRevisionsUnavailable.
func (r *SQLiteRepository) ListEffectiveRuleRevisions(ctx context.Context, options ScopedReadOptions) ([]RuleRevision, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return nil, ErrRuleRevisionsUnavailable
	}
	nowMs := EvaluationTime(ctx).UnixMilli()
	args := []any{nowMs, nowMs, nowMs}
	scopeWhere, err := ruleRevisionScopePredicates(options.Scope, options.AllAgents, &args)
	if err != nil {
		return nil, err
	}
	where := append([]string{
		"review_status='approved'",
		"(valid_from IS NULL OR valid_from<=?)",
		"(valid_until IS NULL OR valid_until>?)",
		"(expires_at IS NULL OR expires_at>?)",
		"NOT EXISTS (SELECT 1 FROM canonical_rule_revisions newer WHERE newer.project_id=canonical_rule_revisions.project_id AND newer.rule_key=canonical_rule_revisions.rule_key AND newer.review_status='approved' AND newer.ordinal>canonical_rule_revisions.ordinal)",
	}, scopeWhere...)
	columns := ruleRevisionColumnsWithoutContent
	if options.IncludeContent {
		columns = ruleRevisionColumns
	}
	rows, err := r.db.QueryContext(ctx, "SELECT "+columns+" FROM canonical_rule_revisions WHERE "+strings.Join(where, " AND ")+" ORDER BY rule_key ASC, ordinal DESC, revision_id ASC", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RuleRevision
	for rows.Next() {
		rev, scanErr := scanRuleRevision(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CheckRuleRevisionEffective reports whether itemID exists in
// canonical_rule_revisions and, if so, whether it is currently effective at
// EvaluationTime(ctx). On pre-migration-14 read-only stores it reports
// (false, true, nil).
func (r *SQLiteRepository) CheckRuleRevisionEffective(ctx context.Context, itemID string) (bool, bool, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return false, true, nil
	}
	var exists int
	err := r.db.QueryRowContext(ctx, "SELECT 1 FROM canonical_rule_revisions WHERE revision_id=?", itemID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	nowMs := EvaluationTime(ctx).UnixMilli()
	var effective int
	err = r.db.QueryRowContext(ctx, `SELECT 1 FROM canonical_rule_revisions rr
		WHERE rr.revision_id=?
		AND rr.review_status='approved'
		AND (rr.valid_from IS NULL OR rr.valid_from<=?)
		AND (rr.valid_until IS NULL OR rr.valid_until>?)
		AND (rr.expires_at IS NULL OR rr.expires_at>?)
		AND NOT EXISTS (SELECT 1 FROM canonical_rule_revisions newer
			WHERE newer.project_id=rr.project_id
			AND newer.rule_key=rr.rule_key
			AND newer.review_status='approved'
			AND newer.ordinal>rr.ordinal)`, itemID, nowMs, nowMs, nowMs).Scan(&effective)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	return true, true, nil
}
