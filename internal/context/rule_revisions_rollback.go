package context

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// RollbackRuleRevisionInput specifies a replayable rollback of a project-local
// rule chain to an earlier approved, in-window revision snapshot.
type RollbackRuleRevisionInput struct {
	RuleKey                string
	Scope                  Scope
	ExpectedHeadRevisionID string
	TargetRevisionID       string
	ReviewedBy             string
	ReviewedAt             *time.Time
}

// RollbackRuleRevision restores a previously approved rule snapshot by
// appending a new explicitly approved revision on top of
// ExpectedHeadRevisionID. The immutable target row, its ID, provenance, and
// review record stay untouched; the new revision receives a distinct RevisionID,
// copies kind, content, evidence, and validity window, and links the target via
// SourceRef{Type: "rollback", Ref: TargetRevisionID}. Copied fields are
// canonical snapshot values from the immutable target row, not caller input,
// so they are appended without re-normalization or re-redaction.
//
// The append transaction validates ExpectedHeadRevisionID against the current
// write head, so concurrent edits produce ErrRuleRevisionConflict.
func (r *SQLiteRepository) RollbackRuleRevision(ctx context.Context, input RollbackRuleRevisionInput) (RuleRevision, error) {
	if !r.schemaAtLeast(schemaVersionRuleRevisions) {
		return RuleRevision{}, ErrRuleRevisionsUnavailable
	}
	scope := trimScope(input.Scope)
	ruleKey := strings.TrimSpace(input.RuleKey)
	expectedHead := strings.TrimSpace(input.ExpectedHeadRevisionID)
	targetID := strings.TrimSpace(input.TargetRevisionID)
	reviewedBy := strings.TrimSpace(input.ReviewedBy)
	reviewedAt := normalizeOptionalUTCMillis(input.ReviewedAt)

	if scope.ProjectID == "" {
		return RuleRevision{}, fmt.Errorf("%w: project scope is required", ErrInvalidRuleRevision)
	}
	if ruleKey == "" {
		return RuleRevision{}, fmt.Errorf("%w: rule key is required", ErrInvalidRuleRevision)
	}
	if expectedHead == "" {
		return RuleRevision{}, fmt.Errorf("%w: expected head revision id is required", ErrInvalidRuleRevision)
	}
	if targetID == "" {
		return RuleRevision{}, fmt.Errorf("%w: rollback target revision id is required", ErrInvalidRuleRevision)
	}
	if reviewedBy == "" || reviewedAt == nil {
		return RuleRevision{}, fmt.Errorf("%w: rollback revision requires reviewed_by and reviewed_at", ErrInvalidRuleRevision)
	}
	if targetID == expectedHead {
		return RuleRevision{}, fmt.Errorf("%w: rollback target %q cannot be the expected head revision", ErrInvalidRuleRevision, targetID)
	}

	target, err := r.GetRuleRevisionScoped(ctx, targetID, ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil {
		if errors.Is(err, ErrReadScopeDenied) {
			return RuleRevision{}, err
		}
		if errors.Is(err, sql.ErrNoRows) {
			return RuleRevision{}, fmt.Errorf("%w: rollback target %q: %w", ErrInvalidRuleRevision, targetID, err)
		}
		return RuleRevision{}, err
	}
	if target.Scope != scope {
		return RuleRevision{}, fmt.Errorf("%w: rollback target %q scope does not match rollback scope", ErrInvalidRuleRevision, targetID)
	}
	if target.RuleKey != ruleKey {
		return RuleRevision{}, fmt.Errorf("%w: rollback target %q belongs to rule %q, want %q", ErrInvalidRuleRevision, targetID, target.RuleKey, ruleKey)
	}
	if target.ReviewStatus != RuleReviewApproved {
		return RuleRevision{}, fmt.Errorf("%w: rollback target %q has review status %q, want approved", ErrInvalidRuleRevision, targetID, target.ReviewStatus)
	}

	now := EvaluationTime(ctx)
	nowMs := now.UnixMilli()
	if target.ValidFrom != nil && target.ValidFrom.UnixMilli() > nowMs {
		return RuleRevision{}, fmt.Errorf("%w: rollback target %q is not yet valid at evaluation time", ErrInvalidRuleRevision, targetID)
	}
	if target.ValidUntil != nil && target.ValidUntil.UnixMilli() <= nowMs {
		return RuleRevision{}, fmt.Errorf("%w: rollback target %q is past valid_until at evaluation time", ErrInvalidRuleRevision, targetID)
	}
	if target.ExpiresAt != nil && target.ExpiresAt.UnixMilli() <= nowMs {
		return RuleRevision{}, fmt.Errorf("%w: rollback target %q is expired at evaluation time", ErrInvalidRuleRevision, targetID)
	}

	return r.appendRuleRevision(ctx, RuleRevision{
		RuleKey:              target.RuleKey,
		SupersedesRevisionID: expectedHead,
		Kind:                 target.Kind,
		Content:              target.Content,
		ContentHash:          target.ContentHash,
		Scope:                scope,
		Source:               SourceRef{Type: "rollback", Ref: target.RevisionID, Path: target.Source.Path},
		Evidence:             slices.Clone(target.Evidence),
		ValidFrom:            target.ValidFrom,
		ValidUntil:           target.ValidUntil,
		ExpiresAt:            target.ExpiresAt,
		ReviewStatus:         RuleReviewApproved,
		ReviewedBy:           RedactSecrets(reviewedBy),
		ReviewedAt:           reviewedAt,
		CreatedAt:            now.UTC().Truncate(time.Millisecond),
	})
}
