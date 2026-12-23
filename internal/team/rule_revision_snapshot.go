package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/utils"
)

var (
	// ErrRuleRevisionUnsafeBoundary reports that a confirmed rule revision
	// cannot be applied because at least one task is actively running or verifying.
	ErrRuleRevisionUnsafeBoundary = errors.New("cannot apply rule revision while tasks are in progress or verifying")
	// ErrRuleRevisionNotificationNotFound reports an unknown notification ID.
	ErrRuleRevisionNotificationNotFound = errors.New("rule revision notification not found")
	// ErrRuleRevisionDecisionConflict reports an attempt to flip a previously
	// recorded confirm/reject decision for a notification.
	ErrRuleRevisionDecisionConflict = errors.New("rule revision notification decision conflicts with recorded state")
	// ErrRuleRevisionScopeViolation reports a rule revision missing, corrupted,
	// or outside the coordinator's authorized project/team scope.
	ErrRuleRevisionScopeViolation = errors.New("rule revision is outside the authorized scope or mismatched")
)

// RuleRevisionBinding pins one effective canonical rule revision by identity
// and content digest. Rule prose is never stored in SessionData or run events.
type RuleRevisionBinding struct {
	RuleKey     string `json:"rule_key"`
	RevisionID  string `json:"revision_id"`
	Ordinal     int64  `json:"ordinal"`
	ContentHash string `json:"content_hash"`
}

// InvocationRuleSnapshot freezes the set of effective canonical rule revisions
// admitted for an active invocation generation.
type InvocationRuleSnapshot struct {
	SnapshotID     string                `json:"snapshot_id"`
	RunID          string                `json:"run_id,omitempty"`
	ProjectID      string                `json:"project_id"`
	TeamID         string                `json:"team_id,omitempty"`
	Generation     int                   `json:"generation"`
	Bindings       []RuleRevisionBinding `json:"bindings,omitempty"`
	Digest         string                `json:"digest"`
	NotificationID string                `json:"notification_id,omitempty"`
	ConfirmedBy    string                `json:"confirmed_by,omitempty"`
	ConfirmedAt    *time.Time            `json:"confirmed_at,omitempty"`
	CreatedAt      time.Time             `json:"created_at"`
}

// RuleRevisionChangeKind classifies a rule delta between a bound snapshot and
// the current effective rule set.
type RuleRevisionChangeKind string

const (
	RuleRevisionAdded   RuleRevisionChangeKind = "added"
	RuleRevisionUpdated RuleRevisionChangeKind = "updated"
	RuleRevisionRemoved RuleRevisionChangeKind = "removed"
)

// RuleRevisionDiff describes one rule key change without embedding rule content.
type RuleRevisionDiff struct {
	RuleKey        string                 `json:"rule_key"`
	Kind           RuleRevisionChangeKind `json:"kind"`
	FromRevisionID string                 `json:"from_revision_id,omitempty"`
	FromOrdinal    int64                  `json:"from_ordinal,omitempty"`
	FromHash       string                 `json:"from_hash,omitempty"`
	ToRevisionID   string                 `json:"to_revision_id,omitempty"`
	ToOrdinal      int64                  `json:"to_ordinal,omitempty"`
	ToHash         string                 `json:"to_hash,omitempty"`
}

// RuleRevisionMismatch is the computed delta between an active invocation's
// pinned snapshot and the repository's current effective rule revisions.
type RuleRevisionMismatch struct {
	BoundSnapshotID string                `json:"bound_snapshot_id"`
	BoundDigest     string                `json:"bound_digest"`
	TargetDigest    string                `json:"target_digest"`
	TargetBindings  []RuleRevisionBinding `json:"target_bindings,omitempty"`
	Diffs           []RuleRevisionDiff    `json:"diffs"`
}

// RuleRevisionNotificationStatus tracks the lifecycle of one mismatch notice.
type RuleRevisionNotificationStatus string

const (
	RuleRevisionNotificationPending   RuleRevisionNotificationStatus = "pending"
	RuleRevisionNotificationConfirmed RuleRevisionNotificationStatus = "confirmed"
	RuleRevisionNotificationRejected  RuleRevisionNotificationStatus = "rejected"
	RuleRevisionNotificationApplied   RuleRevisionNotificationStatus = "applied"
)

// RuleRevisionNotification records a durable, content-free revision mismatch
// notice and its explicit confirm/reject/apply transitions.
type RuleRevisionNotification struct {
	NotificationID           string                         `json:"notification_id"`
	RunID                    string                         `json:"run_id,omitempty"`
	ProjectID                string                         `json:"project_id"`
	TeamID                   string                         `json:"team_id,omitempty"`
	BoundSnapshotID          string                         `json:"bound_snapshot_id"`
	BoundDigest              string                         `json:"bound_digest"`
	TargetDigest             string                         `json:"target_digest"`
	TargetBindings           []RuleRevisionBinding          `json:"target_bindings,omitempty"`
	Diffs                    []RuleRevisionDiff             `json:"diffs"`
	Status                   RuleRevisionNotificationStatus `json:"status"`
	DecidedBy                string                         `json:"decided_by,omitempty"`
	DecidedAt                *time.Time                     `json:"decided_at,omitempty"`
	Reason                   string                         `json:"reason,omitempty"`
	AppliedSnapshotID        string                         `json:"applied_snapshot_id,omitempty"`
	ContextManifestRequestID string                         `json:"context_manifest_request_id,omitempty"`
	AcceptanceState          AcceptanceState                `json:"acceptance_state,omitempty"`
	CreatedAt                time.Time                      `json:"created_at"`
	AppliedAt                *time.Time                     `json:"applied_at,omitempty"`
}

// RuleRevisionDecisionPayload is the canonical event payload for an explicit
// confirm or reject decision on a pending rule revision notification.
type RuleRevisionDecisionPayload struct {
	NotificationID string                         `json:"notification_id"`
	RunID          string                         `json:"run_id,omitempty"`
	Decision       RuleRevisionNotificationStatus `json:"decision"`
	Actor          string                         `json:"actor"`
	Reason         string                         `json:"reason,omitempty"`
	DecidedAt      time.Time                      `json:"decided_at"`
}

// RuleRevisionRecompiledPayload records safe-boundary application of a
// confirmed rule revision notification.
type RuleRevisionRecompiledPayload struct {
	NotificationID           string          `json:"notification_id"`
	RunID                    string          `json:"run_id,omitempty"`
	PreviousSnapshotID       string          `json:"previous_snapshot_id"`
	AppliedSnapshotID        string          `json:"applied_snapshot_id"`
	ContextManifestRequestID string          `json:"context_manifest_request_id"`
	AcceptanceState          AcceptanceState `json:"acceptance_state"`
	RetainedCompletedTaskIDs []string        `json:"retained_completed_task_ids,omitempty"`
	AppliedAt                time.Time       `json:"applied_at"`
}

// RuleRevisionRecompileResult summarizes a safe-boundary recompile and
// re-acceptance run. Acceptance reflects the real verifier outcome.
type RuleRevisionRecompileResult struct {
	Notification             *RuleRevisionNotification
	Snapshot                 *InvocationRuleSnapshot
	Compiled                 CompiledContext
	ContextManifest          ContextInjectionManifest
	MemoryManifest           *MemoryInjectionManifest
	Acceptance               *AcceptanceResult
	AcceptanceError          error
	RetainedCompletedTaskIDs []string
}

type ruleRevisionEffectiveLister interface {
	ListEffectiveRuleRevisions(context.Context, contextstore.ScopedReadOptions) ([]contextstore.RuleRevision, error)
}

type ruleRevisionScopedReader interface {
	GetRuleRevisionScoped(context.Context, string, contextstore.ScopedReadOptions) (contextstore.RuleRevision, error)
}

func computeRuleBindingsDigest(bindings []RuleRevisionBinding) string {
	if len(bindings) == 0 {
		bindings = nil
	}
	data, _ := json.Marshal(bindings)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sortedRuleBindings(revs []contextstore.RuleRevision) []RuleRevisionBinding {
	if len(revs) == 0 {
		return nil
	}
	out := make([]RuleRevisionBinding, 0, len(revs))
	for _, rev := range revs {
		out = append(out, RuleRevisionBinding{
			RuleKey:     rev.RuleKey,
			RevisionID:  rev.RevisionID,
			Ordinal:     rev.Ordinal,
			ContentHash: rev.ContentHash,
		})
	}
	slices.SortFunc(out, func(a, b RuleRevisionBinding) int {
		if c := strings.Compare(a.RuleKey, b.RuleKey); c != 0 {
			return c
		}
		if a.Ordinal != b.Ordinal {
			if a.Ordinal > b.Ordinal {
				return -1
			}
			return 1
		}
		return strings.Compare(a.RevisionID, b.RevisionID)
	})
	return out
}

func buildRuleSnapshotID(runID, projectID string, generation int, digest string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s", runID, projectID, generation, digest)))
	return "rulesnap-" + hex.EncodeToString(sum[:12])
}

func buildRuleNotificationID(boundSnapshotID, targetDigest string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s", boundSnapshotID, targetDigest)))
	return "rulenotif-" + hex.EncodeToString(sum[:12])
}

func diffRuleBindings(bound, target []RuleRevisionBinding) []RuleRevisionDiff {
	boundMap := make(map[string]RuleRevisionBinding, len(bound))
	for _, b := range bound {
		boundMap[b.RuleKey] = b
	}
	targetMap := make(map[string]RuleRevisionBinding, len(target))
	for _, t := range target {
		targetMap[t.RuleKey] = t
	}
	keys := make([]string, 0, len(boundMap)+len(targetMap))
	for k := range boundMap {
		keys = append(keys, k)
	}
	for k := range targetMap {
		if _, ok := boundMap[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var diffs []RuleRevisionDiff
	for _, k := range keys {
		b, hasB := boundMap[k]
		t, hasT := targetMap[k]
		switch {
		case !hasB && hasT:
			diffs = append(diffs, RuleRevisionDiff{
				RuleKey: k, Kind: RuleRevisionAdded,
				ToRevisionID: t.RevisionID, ToOrdinal: t.Ordinal, ToHash: t.ContentHash,
			})
		case hasB && !hasT:
			diffs = append(diffs, RuleRevisionDiff{
				RuleKey: k, Kind: RuleRevisionRemoved,
				FromRevisionID: b.RevisionID, FromOrdinal: b.Ordinal, FromHash: b.ContentHash,
			})
		case b.RevisionID != t.RevisionID || b.ContentHash != t.ContentHash:
			diffs = append(diffs, RuleRevisionDiff{
				RuleKey: k, Kind: RuleRevisionUpdated,
				FromRevisionID: b.RevisionID, FromOrdinal: b.Ordinal, FromHash: b.ContentHash,
				ToRevisionID: t.RevisionID, ToOrdinal: t.Ordinal, ToHash: t.ContentHash,
			})
		}
	}
	return diffs
}

// hasSessionData reports whether SessionData has already been initialized
// without lazily creating one (which would stamp CreatedAt and alter
// contextScope().SessionID).
func (c *Coordinator) hasSessionData() bool {
	if c == nil {
		return false
	}
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	return c.sessionData != nil
}

// ActiveRuleSnapshot returns a clone of the currently pinned invocation rule
// snapshot, or nil when none is bound.
func (c *Coordinator) ActiveRuleSnapshot() *InvocationRuleSnapshot {
	if c == nil {
		return nil
	}
	var out *InvocationRuleSnapshot
	c.viewSessionData(func(sd *SessionData) {
		for i := range sd.RuleRevisionSnapshots {
			if sd.RuleRevisionSnapshots[i].SnapshotID == sd.ActiveRuleSnapshotID && sd.ActiveRuleSnapshotID != "" {
				out = cloneInvocationRuleSnapshot(&sd.RuleRevisionSnapshots[i])
				return
			}
		}
	})
	return out
}

// EnsureInvocationRuleSnapshot returns the active invocation's pinned rule
// snapshot. A new invocation binds the current effective rules; recovery or
// continuation keeps the snapshot that was active when the invocation began.
func (c *Coordinator) EnsureInvocationRuleSnapshot(ctx context.Context) (*InvocationRuleSnapshot, error) {
	if c == nil || c.session == nil {
		return nil, nil
	}
	if active := c.ActiveRuleSnapshot(); active != nil {
		if resume, _ := ctx.Value(sessionResumeKey{}).(bool); resume || active.RunID == c.contextRunID() {
			return active, nil
		}
	}
	lister, ok := c.contextRepo.(ruleRevisionEffectiveLister)
	if !ok || c.contextRepo == nil {
		return nil, nil
	}
	scope := c.contextScope()
	if strings.TrimSpace(scope.ProjectID) == "" {
		return nil, nil
	}
	revs, err := lister.ListEffectiveRuleRevisions(ctx, contextstore.ScopedReadOptions{Scope: scope})
	if errors.Is(err, contextstore.ErrRuleRevisionsUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list effective rule revisions: %w", err)
	}
	// Do not lazily initialize SessionData just to record an empty rule set;
	// mutateSessionData stamps CreatedAt, which changes contextScope().SessionID
	// for session-less coordinators.
	if len(revs) == 0 && !c.hasSessionData() {
		return nil, nil
	}
	bindings := sortedRuleBindings(revs)
	digest := computeRuleBindingsDigest(bindings)
	generation := 1
	c.viewSessionData(func(sd *SessionData) {
		for _, existing := range sd.RuleRevisionSnapshots {
			if existing.Generation >= generation {
				generation = existing.Generation + 1
			}
		}
	})
	runID := c.contextRunID()
	snap := InvocationRuleSnapshot{
		SnapshotID: buildRuleSnapshotID(runID, scope.ProjectID, generation, digest),
		RunID:      runID,
		ProjectID:  scope.ProjectID,
		TeamID:     scope.TeamID,
		Generation: generation,
		Bindings:   bindings,
		Digest:     digest,
		CreatedAt:  contextstore.EvaluationTime(ctx).UTC(),
	}
	if err := c.persistRuleSnapshotBound(snap); err != nil {
		return nil, err
	}
	return cloneInvocationRuleSnapshot(&snap), nil
}

func (c *Coordinator) persistRuleSnapshotBound(snap InvocationRuleSnapshot) error {
	if c.hasDurableEventJournal() {
		raw, err := json.Marshal(snap)
		if err != nil {
			return err
		}
		key := "rule_revision_snapshot_bound:" + snap.SnapshotID
		event := RunEvent{
			Type:           string(EventRuleRevisionSnapshotBound),
			Actor:          "runtime",
			Timestamp:      snap.CreatedAt.Format(time.RFC3339Nano),
			IdempotencyKey: key,
			Payload:        raw,
		}
		if _, err := c.emitEventOnce(key, event); err != nil {
			return fmt.Errorf("emit %s: %w", EventRuleRevisionSnapshotBound, err)
		}
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		appendRuleRevisionSnapshot(sd, snap)
		return nil
	}); err != nil {
		return err
	}
	if c.session != nil && c.session.Workspace != "" {
		if err := c.persistSession("persist rule revision snapshot"); err != nil {
			return err
		}
	}
	return nil
}

// DetectRuleRevisionMismatch compares the active invocation's pinned rule
// snapshot against the repository's current effective rule revisions.
func (c *Coordinator) DetectRuleRevisionMismatch(ctx context.Context) (*RuleRevisionMismatch, error) {
	active := c.ActiveRuleSnapshot()
	if active == nil {
		return nil, nil
	}
	lister, ok := c.contextRepo.(ruleRevisionEffectiveLister)
	if !ok || c.contextRepo == nil {
		return nil, nil
	}
	scope := c.contextScope()
	revs, err := lister.ListEffectiveRuleRevisions(ctx, contextstore.ScopedReadOptions{Scope: scope})
	if errors.Is(err, contextstore.ErrRuleRevisionsUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("detect rule revision mismatch: %w", err)
	}
	targetBindings := sortedRuleBindings(revs)
	targetDigest := computeRuleBindingsDigest(targetBindings)
	if targetDigest == active.Digest {
		return nil, nil
	}
	diffs := diffRuleBindings(active.Bindings, targetBindings)
	if len(diffs) == 0 {
		return nil, nil
	}
	return &RuleRevisionMismatch{
		BoundSnapshotID: active.SnapshotID,
		BoundDigest:     active.Digest,
		TargetDigest:    targetDigest,
		TargetBindings:  targetBindings,
		Diffs:           diffs,
	}, nil
}

// NotifyRuleRevisionMismatch records a durable notification when the active
// snapshot differs from the live effective rule set. Repeated calls for the
// same (bound snapshot, target digest) return the existing notification with
// created=false and never alter the active snapshot.
func (c *Coordinator) NotifyRuleRevisionMismatch(ctx context.Context) (*RuleRevisionNotification, bool, error) {
	mismatch, err := c.DetectRuleRevisionMismatch(ctx)
	if err != nil || mismatch == nil {
		return nil, false, err
	}
	active := c.ActiveRuleSnapshot()
	if active == nil {
		return nil, false, nil
	}
	runID := c.contextRunID()
	scope := c.contextScope()
	notifID := buildRuleNotificationID(mismatch.BoundSnapshotID, mismatch.TargetDigest)
	var existing *RuleRevisionNotification
	c.viewSessionData(func(sd *SessionData) {
		for i := range sd.RuleRevisionNotifications {
			if sd.RuleRevisionNotifications[i].NotificationID == notifID {
				existing = cloneRuleRevisionNotification(&sd.RuleRevisionNotifications[i])
				return
			}
		}
	})
	if existing != nil {
		return existing, false, nil
	}
	notif := RuleRevisionNotification{
		NotificationID:  notifID,
		RunID:           runID,
		ProjectID:       scope.ProjectID,
		TeamID:          scope.TeamID,
		BoundSnapshotID: mismatch.BoundSnapshotID,
		BoundDigest:     mismatch.BoundDigest,
		TargetDigest:    mismatch.TargetDigest,
		TargetBindings:  slices.Clone(mismatch.TargetBindings),
		Diffs:           slices.Clone(mismatch.Diffs),
		Status:          RuleRevisionNotificationPending,
		CreatedAt:       contextstore.EvaluationTime(ctx).UTC(),
	}
	if c.hasDurableEventJournal() {
		raw, err := json.Marshal(notif)
		if err != nil {
			return nil, false, err
		}
		key := "rule_revision_notified:" + notif.NotificationID
		event := RunEvent{
			Type:           string(EventRuleRevisionNotified),
			Actor:          "runtime",
			Timestamp:      notif.CreatedAt.Format(time.RFC3339Nano),
			IdempotencyKey: key,
			Payload:        raw,
		}
		if _, err := c.emitEventOnce(key, event); err != nil {
			return nil, false, fmt.Errorf("emit %s: %w", EventRuleRevisionNotified, err)
		}
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		appendRuleRevisionNotification(sd, notif)
		return nil
	}); err != nil {
		return nil, false, err
	}
	if c.session != nil && c.session.Workspace != "" {
		if err := c.persistSession("persist rule revision notification"); err != nil {
			return nil, false, err
		}
	}
	c.report(c.newEvent("step").withMessage(fmt.Sprintf("rule revision mismatch detected (%d change(s)); awaiting explicit confirmation", len(notif.Diffs))))
	return cloneRuleRevisionNotification(&notif), true, nil
}

func (c *Coordinator) verifyRuleBindingsInScope(ctx context.Context, bindings []RuleRevisionBinding) error {
	if len(bindings) == 0 {
		return nil
	}
	reader, ok := c.contextRepo.(ruleRevisionScopedReader)
	if !ok || c.contextRepo == nil {
		return fmt.Errorf("%w: context repository cannot verify scoped rule revisions", ErrRuleRevisionScopeViolation)
	}
	scope := c.contextScope()
	for _, b := range bindings {
		rev, err := reader.GetRuleRevisionScoped(ctx, b.RevisionID, contextstore.ScopedReadOptions{Scope: scope})
		if err != nil {
			return fmt.Errorf("%w: %s: %v", ErrRuleRevisionScopeViolation, b.RevisionID, err)
		}
		if rev.RuleKey != b.RuleKey || rev.Ordinal != b.Ordinal || rev.ContentHash != b.ContentHash {
			return fmt.Errorf("%w: binding mismatch for %s", ErrRuleRevisionScopeViolation, b.RevisionID)
		}
	}
	return nil
}

// ConfirmRuleRevisionNotification explicitly confirms a pending mismatch
// notification without switching the active snapshot. Re-confirming an already
// confirmed or applied notification is idempotent.
func (c *Coordinator) ConfirmRuleRevisionNotification(ctx context.Context, notificationID, actor string) (*RuleRevisionNotification, error) {
	notificationID = strings.TrimSpace(notificationID)
	actor = strings.TrimSpace(utils.RedactSecrets(actor))
	if notificationID == "" || actor == "" {
		return nil, fmt.Errorf("notification_id and actor are required")
	}
	notif, found := c.lookupRuleNotification(notificationID)
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrRuleRevisionNotificationNotFound, notificationID)
	}
	switch notif.Status {
	case RuleRevisionNotificationConfirmed, RuleRevisionNotificationApplied:
		return notif, nil
	case RuleRevisionNotificationRejected:
		return nil, fmt.Errorf("%w: notification %s was already rejected", ErrRuleRevisionDecisionConflict, notificationID)
	}
	if err := c.verifyRuleBindingsInScope(ctx, notif.TargetBindings); err != nil {
		return nil, err
	}
	decidedAt := contextstore.EvaluationTime(ctx).UTC()
	payload := RuleRevisionDecisionPayload{
		NotificationID: notificationID,
		RunID:          c.contextRunID(),
		Decision:       RuleRevisionNotificationConfirmed,
		Actor:          actor,
		DecidedAt:      decidedAt,
	}
	if err := c.persistRuleRevisionDecision(payload); err != nil {
		return nil, err
	}
	updated, _ := c.lookupRuleNotification(notificationID)
	return updated, nil
}

// RejectRuleRevisionNotification explicitly rejects a pending mismatch
// notification. The active invocation snapshot remains pinned unchanged.
func (c *Coordinator) RejectRuleRevisionNotification(ctx context.Context, notificationID, actor, reason string) (*RuleRevisionNotification, error) {
	notificationID = strings.TrimSpace(notificationID)
	actor = strings.TrimSpace(utils.RedactSecrets(actor))
	reason = strings.TrimSpace(utils.RedactSecrets(reason))
	if notificationID == "" || actor == "" {
		return nil, fmt.Errorf("notification_id and actor are required")
	}
	notif, found := c.lookupRuleNotification(notificationID)
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrRuleRevisionNotificationNotFound, notificationID)
	}
	switch notif.Status {
	case RuleRevisionNotificationRejected:
		return notif, nil
	case RuleRevisionNotificationConfirmed, RuleRevisionNotificationApplied:
		return nil, fmt.Errorf("%w: notification %s was already %s", ErrRuleRevisionDecisionConflict, notificationID, notif.Status)
	}
	decidedAt := contextstore.EvaluationTime(ctx).UTC()
	payload := RuleRevisionDecisionPayload{
		NotificationID: notificationID,
		RunID:          c.contextRunID(),
		Decision:       RuleRevisionNotificationRejected,
		Actor:          actor,
		Reason:         reason,
		DecidedAt:      decidedAt,
	}
	if err := c.persistRuleRevisionDecision(payload); err != nil {
		return nil, err
	}
	updated, _ := c.lookupRuleNotification(notificationID)
	return updated, nil
}

func (c *Coordinator) persistRuleRevisionDecision(payload RuleRevisionDecisionPayload) error {
	if c.hasDurableEventJournal() {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("rule_revision_decision:%s:%s", payload.NotificationID, payload.Decision)
		event := RunEvent{
			Type:           string(EventRuleRevisionDecision),
			Actor:          payload.Actor,
			Timestamp:      payload.DecidedAt.Format(time.RFC3339Nano),
			IdempotencyKey: key,
			Payload:        raw,
		}
		if _, err := c.emitEventOnce(key, event); err != nil {
			return fmt.Errorf("emit %s: %w", EventRuleRevisionDecision, err)
		}
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		applyRuleRevisionDecision(sd, payload)
		return nil
	}); err != nil {
		return err
	}
	if c.session != nil && c.session.Workspace != "" {
		if err := c.persistSession("persist rule revision decision"); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) lookupRuleNotification(notificationID string) (*RuleRevisionNotification, bool) {
	var out *RuleRevisionNotification
	c.viewSessionData(func(sd *SessionData) {
		for i := range sd.RuleRevisionNotifications {
			if sd.RuleRevisionNotifications[i].NotificationID == notificationID {
				out = cloneRuleRevisionNotification(&sd.RuleRevisionNotifications[i])
				return
			}
		}
	})
	return out, out != nil
}

func (c *Coordinator) ruleRevisionSafeBoundary() error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return nil
	}
	for _, task := range c.taskTracker.TodoList().Items() {
		if task == nil {
			continue
		}
		if task.Status == TaskInProgress || task.Status == TaskVerifying {
			return fmt.Errorf("%w: task %s is %s", ErrRuleRevisionUnsafeBoundary, task.ID, task.Status)
		}
	}
	return nil
}

// ApplyConfirmedRuleRevisionAtSafeBoundary switches to the latest confirmed
// notification matching the active snapshot, recompiles context, and re-runs
// acceptance without modifying completed tasks, receipts, or historical exposure.
func (c *Coordinator) ApplyConfirmedRuleRevisionAtSafeBoundary(ctx context.Context, request ContextRequest, response string) (*RuleRevisionRecompileResult, bool, error) {
	if err := c.ruleRevisionSafeBoundary(); err != nil {
		return nil, false, err
	}
	active := c.ActiveRuleSnapshot()
	if active == nil {
		return nil, false, nil
	}
	var confirmed *RuleRevisionNotification
	c.viewSessionData(func(sd *SessionData) {
		for i := len(sd.RuleRevisionNotifications) - 1; i >= 0; i-- {
			n := &sd.RuleRevisionNotifications[i]
			if n.Status == RuleRevisionNotificationConfirmed && n.BoundSnapshotID == active.SnapshotID {
				confirmed = cloneRuleRevisionNotification(n)
				return
			}
		}
	})
	if confirmed == nil {
		return nil, false, nil
	}
	if err := c.verifyRuleBindingsInScope(ctx, confirmed.TargetBindings); err != nil {
		return nil, false, err
	}
	now := contextstore.EvaluationTime(ctx).UTC()
	generation := active.Generation + 1
	c.viewSessionData(func(sd *SessionData) {
		for _, existing := range sd.RuleRevisionSnapshots {
			if existing.Generation >= generation {
				generation = existing.Generation + 1
			}
		}
	})
	runID := c.contextRunID()
	scope := c.contextScope()
	newSnap := InvocationRuleSnapshot{
		SnapshotID:     buildRuleSnapshotID(runID, scope.ProjectID, generation, confirmed.TargetDigest),
		RunID:          runID,
		ProjectID:      scope.ProjectID,
		TeamID:         scope.TeamID,
		Generation:     generation,
		Bindings:       slices.Clone(confirmed.TargetBindings),
		Digest:         confirmed.TargetDigest,
		NotificationID: confirmed.NotificationID,
		ConfirmedBy:    confirmed.DecidedBy,
		ConfirmedAt:    cloneTimePtr(confirmed.DecidedAt),
		CreatedAt:      now,
	}
	if err := c.persistRuleSnapshotBound(newSnap); err != nil {
		return nil, false, err
	}
	// The recompile is not another model call: it must not replace the
	// checkpoint manifest that the model actually consumed. Give it a distinct
	// request identity and record it as prepared context.
	recompileRequest := request
	recompileAction := "rule_revision_recompile:" + confirmed.NotificationID
	if action := strings.TrimSpace(recompileRequest.ActionType); action != "" {
		recompileAction = action + "|" + recompileAction
	}
	recompileRequest.ActionType = recompileAction
	recompileRequest.AssignRequestID()
	route, err := c.contextRouter().Route(ctx, recompileRequest)
	if err != nil {
		return nil, false, fmt.Errorf("recompile rule revision route: %w", err)
	}
	compiled, err := c.ContextCompiler().CompileCoordinatorContext(ctx, CoordinatorContextInput{
		Request:         recompileRequest,
		Goal:            recompileRequest.Goal,
		ModelContext:    ModelContextSpec{ContextWindow: 32000},
		CanonicalMemory: &route.Bundle,
	})
	if err != nil {
		return nil, false, fmt.Errorf("recompile rule revision context: %w", err)
	}
	contextManifest, err := c.buildAndPersistPreparedContextManifest(recompileRequest, compiled, route.Decisions, "coordinator", now, ctx)
	if err != nil {
		return nil, false, fmt.Errorf("persist recompiled context manifest: %w", err)
	}
	var memoryManifest *MemoryInjectionManifest
	if c.session != nil {
		memoryManifest = buildMemoryInjectionManifestFromContextManifest(compiled, &contextManifest, runID, request.TaskID, request.Attempt, "coordinator", request.RetrievalQuery(), c.session.Config.MemoryLearning)
		c.emitMemoryRetrievalEvents(memoryManifest)
	}
	var retainedCompleted []string
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		for _, task := range c.taskTracker.TodoList().Items() {
			if task != nil && task.Status == TaskDone {
				retainedCompleted = append(retainedCompleted, task.ID)
			}
		}
		slices.Sort(retainedCompleted)
	}
	acceptance, accErr := c.runAcceptance(ctx, response)
	acceptanceState := AcceptanceFailed
	if acceptance != nil && acceptance.State != "" {
		acceptanceState = acceptance.State
	}
	recompiledPayload := RuleRevisionRecompiledPayload{
		NotificationID:           confirmed.NotificationID,
		RunID:                    runID,
		PreviousSnapshotID:       active.SnapshotID,
		AppliedSnapshotID:        newSnap.SnapshotID,
		ContextManifestRequestID: contextManifest.RequestID,
		AcceptanceState:          acceptanceState,
		RetainedCompletedTaskIDs: slices.Clone(retainedCompleted),
		AppliedAt:                now,
	}
	if c.hasDurableEventJournal() {
		raw, err := json.Marshal(recompiledPayload)
		if err != nil {
			return nil, false, err
		}
		key := "rule_revision_recompiled:" + confirmed.NotificationID
		event := RunEvent{
			Type:           string(EventRuleRevisionRecompiled),
			Actor:          "runtime",
			Timestamp:      now.Format(time.RFC3339Nano),
			IdempotencyKey: key,
			Payload:        raw,
		}
		if _, err := c.emitEventOnce(key, event); err != nil {
			return nil, false, fmt.Errorf("emit %s: %w", EventRuleRevisionRecompiled, err)
		}
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		applyRuleRevisionRecompiled(sd, recompiledPayload)
		return nil
	}); err != nil {
		return nil, false, err
	}
	if c.session != nil && c.session.Workspace != "" {
		if err := c.persistSession("persist rule revision recompile"); err != nil {
			return nil, false, err
		}
	}
	updatedNotif, _ := c.lookupRuleNotification(confirmed.NotificationID)
	c.report(c.newEvent("step").withMessage(fmt.Sprintf("rule revision snapshot updated to gen %d (%s); acceptance=%s", newSnap.Generation, newSnap.SnapshotID, acceptanceState)))
	return &RuleRevisionRecompileResult{
		Notification:             updatedNotif,
		Snapshot:                 cloneInvocationRuleSnapshot(&newSnap),
		Compiled:                 compiled,
		ContextManifest:          contextManifest,
		MemoryManifest:           memoryManifest,
		Acceptance:               acceptance,
		AcceptanceError:          accErr,
		RetainedCompletedTaskIDs: retainedCompleted,
	}, true, nil
}
