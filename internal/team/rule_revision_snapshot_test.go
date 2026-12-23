package team

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	contextstore "github.com/kjelly/hufu/internal/context"
)

func setupRuleSnapshotFixture(t *testing.T, baseTime time.Time) (context.Context, string, *contextstore.SQLiteRepository, contextstore.Scope, contextstore.Scope, contextstore.RuleRevision) {
	t.Helper()
	ctx := contextstore.WithEvaluationTime(context.Background(), baseTime)
	workspace := t.TempDir()
	repo, err := contextstore.OpenSQLite(filepath.Join(workspace, "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	scope := contextstore.Scope{ProjectID: "project", TeamID: "team"}
	otherScope := contextstore.Scope{ProjectID: "other-project", TeamID: "team"}
	reviewed := baseTime.Add(-2 * time.Hour)
	rev1, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:      "rule.python-tests",
		Kind:         contextstore.ContextConvention,
		Content:      "verification rule: run tests with pytest before commit",
		Scope:        scope,
		Source:       contextstore.SourceRef{Type: "review", Ref: "pr-1"},
		Evidence:     []contextstore.EvidenceRef{{Type: "test", Ref: "ev-1"}},
		ReviewStatus: contextstore.RuleReviewApproved,
		ReviewedBy:   "maintainer",
		ReviewedAt:   &reviewed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, workspace, repo, scope, otherScope, rev1
}

func newRuleSnapshotCoordinator(t *testing.T, workspace string, repo *contextstore.SQLiteRepository, scope contextstore.Scope, runID string, acceptance string) *Coordinator {
	t.Helper()
	c := newTestCoordinator(t,
		withCoordinatorWorkspace(workspace),
		withTeamConfig(func(cfg *agent.TeamConfig) {
			cfg.Name = scope.TeamID
			cfg.MemoryLearning = agent.DefaultMemoryLearningPolicy()
			cfg.MemoryLearning.Mode = agent.MemoryLearningObserve
			if acceptance != "" {
				cfg.Acceptance = acceptance
			}
		}),
	)
	c.session.Scope.ContextScopeID = scope.ProjectID
	c.contextRepo = repo
	c.executionRunID = runID
	c.acceptanceCmd = acceptance
	c.memoryRankingPolicy = MemoryRuntimeRankingPolicy{CandidateTopK: 10, InjectTopK: 5, MinimumRelevance: 0}
	if loaded := LoadSession(workspace); loaded != nil {
		c.SetSessionData(loaded)
	}
	c.initEventStore()
	t.Cleanup(func() {
		if es := c.eventStore; es != nil {
			_ = es.Close()
		}
	})
	return c
}

func compileSnapshotRequest(t *testing.T, ctx context.Context, c *Coordinator, runID, goal string) (ContextRequest, CompiledContext, ContextInjectionManifest, *MemoryInjectionManifest) {
	t.Helper()
	req := semanticRouteRequest(goal)
	req.RunID = runID
	req.AssignRequestID()
	route, err := c.contextRouter().Route(ctx, req)
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	compiled, err := c.ContextCompiler().CompileCoordinatorContext(ctx, CoordinatorContextInput{
		Request:         req,
		Goal:            req.Goal,
		ModelContext:    ModelContextSpec{ContextWindow: 32000},
		CanonicalMemory: &route.Bundle,
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	cm, err := c.buildAndPersistContextManifest(req, compiled, route.Decisions, "coordinator", contextstore.EvaluationTime(ctx), ctx)
	if err != nil {
		t.Fatalf("persist context manifest: %v", err)
	}
	mm := buildMemoryInjectionManifestFromContextManifest(compiled, &cm, runID, req.TaskID, req.Attempt, "coordinator", req.RetrievalQuery(), c.session.Config.MemoryLearning)
	c.emitMemoryRetrievalEvents(mm)
	return req, compiled, cm, mm
}

func appendApprovedRevision(t *testing.T, ctx context.Context, repo *contextstore.SQLiteRepository, scope contextstore.Scope, ruleKey, supersedes, content, ref string, reviewedAt time.Time) contextstore.RuleRevision {
	t.Helper()
	rev, err := repo.AppendRuleRevision(ctx, contextstore.AppendRuleRevisionInput{
		RuleKey:              ruleKey,
		SupersedesRevisionID: supersedes,
		Kind:                 contextstore.ContextConvention,
		Content:              content,
		Scope:                scope,
		Source:               contextstore.SourceRef{Type: "review", Ref: ref},
		Evidence:             []contextstore.EvidenceRef{{Type: "test", Ref: "ev-" + ref}},
		ReviewStatus:         contextstore.RuleReviewApproved,
		ReviewedBy:           "maintainer",
		ReviewedAt:           &reviewedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func countEventType(t *testing.T, workspace string, eventType EventType) int {
	t.Helper()
	es, err := OpenEventStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()
	events, err := es.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, ev := range events {
		if ev.Type == string(eventType) {
			count++
		}
	}
	return count
}

func coordinatorManifestByRequestID(t *testing.T, session *SessionData, requestID string) ContextInjectionManifest {
	t.Helper()
	if session != nil {
		for _, manifest := range session.CoordinatorContextManifests {
			if manifest.RequestID == requestID {
				return manifest
			}
		}
	}
	t.Fatalf("context manifest %s not found", requestID)
	return ContextInjectionManifest{}
}

func contextManifestIncludes(manifest *ContextInjectionManifest, contextItemID string) bool {
	if manifest == nil {
		return false
	}
	want := manifestItemID(contextItemID)
	for _, item := range manifest.Items {
		if item.ID == want {
			return true
		}
	}
	return false
}

func assertRuleRevisionProjectionMatchesEvents(t *testing.T, workspace string, live *SessionData) {
	t.Helper()
	es, err := OpenEventStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()
	events, err := es.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	replayed := ReduceToSessionData(events)
	if err := compareRuleRevisionProjection(live, replayed); err != nil {
		t.Fatalf("rule revision replay mismatch: %v", err)
	}
}

func TestRuleRevisionSnapshotNoDriftAndNewInvocation(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 10, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)

	// Active invocation c1 binds rev1 (pytest).
	c1 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
	_, compiled1, _, mm1 := compileSnapshotRequest(t, ctx, c1, "run-1", "verification rule tests before commit")
	if !strings.Contains(compiled1.Prompt, "pytest") || !manifestHasContextID(mm1, rev1.RevisionID) {
		t.Fatalf("c1 missing rev1 pytest:\n%s", compiled1.Prompt)
	}
	snap1 := c1.ActiveRuleSnapshot()
	if snap1 == nil || snap1.Generation != 1 || len(snap1.Bindings) != 1 || snap1.Bindings[0].RevisionID != rev1.RevisionID {
		t.Fatalf("unexpected c1 snapshot: %+v", snap1)
	}

	// Revise pytest -> unittest in repo.
	rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-30*time.Minute))

	// New invocation in a fresh workspace gets rev2 (unittest).
	wsNew := t.TempDir()
	cNew := newRuleSnapshotCoordinator(t, wsNew, repo, scope, "run-2", "")
	_, compiledNew, _, mmNew := compileSnapshotRequest(t, ctx, cNew, "run-2", "verification rule tests before commit")
	if !strings.Contains(compiledNew.Prompt, "unittest") || strings.Contains(compiledNew.Prompt, "pytest") || !manifestHasContextID(mmNew, rev2.RevisionID) {
		t.Fatalf("new invocation did not get rev2 unittest:\n%s", compiledNew.Prompt)
	}

	// Active invocation c1 detects mismatch without drifting.
	mismatch, err := c1.DetectRuleRevisionMismatch(ctx)
	if err != nil || mismatch == nil || len(mismatch.Diffs) != 1 {
		t.Fatalf("expected 1 diff mismatch, got %+v err=%v", mismatch, err)
	}
	diff := mismatch.Diffs[0]
	if diff.Kind != RuleRevisionUpdated || diff.FromRevisionID != rev1.RevisionID || diff.ToRevisionID != rev2.RevisionID {
		t.Fatalf("unexpected diff: %+v", diff)
	}

	// While unconfirmed, c1 still compiles rev1 (pytest).
	_, compiledUnconf, _, mmUnconf := compileSnapshotRequest(t, ctx, c1, "run-1", "verification rule tests before commit")
	if !strings.Contains(compiledUnconf.Prompt, "pytest") || strings.Contains(compiledUnconf.Prompt, "unittest") || !manifestHasContextID(mmUnconf, rev1.RevisionID) {
		t.Fatalf("unconfirmed c1 drifted:\n%s", compiledUnconf.Prompt)
	}

	// Notify once; duplicate notify returns created=false and emits no duplicate event.
	notif, created, err := c1.NotifyRuleRevisionMismatch(ctx)
	if err != nil || !created || notif == nil || notif.Status != RuleRevisionNotificationPending {
		t.Fatalf("first notify = %+v created=%v err=%v", notif, created, err)
	}
	notif2, created2, err := c1.NotifyRuleRevisionMismatch(ctx)
	if err != nil || created2 || notif2.NotificationID != notif.NotificationID {
		t.Fatalf("duplicate notify = %+v created=%v err=%v", notif2, created2, err)
	}
	if got := countEventType(t, workspace, EventRuleRevisionNotified); got != 1 {
		t.Fatalf("rule_revision_notified event count = %d, want 1", got)
	}

	// Explicit rejection keeps snapshot pinned on rev1 and blocks later confirmation.
	rejected, err := c1.RejectRuleRevisionNotification(ctx, notif.NotificationID, "operator", "finish current run first")
	if err != nil || rejected.Status != RuleRevisionNotificationRejected {
		t.Fatalf("reject = %+v err=%v", rejected, err)
	}
	if _, err := c1.ConfirmRuleRevisionNotification(ctx, notif.NotificationID, "operator"); !errors.Is(err, ErrRuleRevisionDecisionConflict) {
		t.Fatalf("confirm after reject err = %v, want ErrRuleRevisionDecisionConflict", err)
	}
	if active := c1.ActiveRuleSnapshot(); active == nil || active.SnapshotID != snap1.SnapshotID {
		t.Fatalf("rejected notification changed snapshot: %+v", active)
	}
	_, compiledRej, _, _ := compileSnapshotRequest(t, ctx, c1, "run-1", "verification rule tests before commit")
	if !strings.Contains(compiledRej.Prompt, "pytest") || strings.Contains(compiledRej.Prompt, "unittest") {
		t.Fatalf("rejected c1 drifted:\n%s", compiledRej.Prompt)
	}
}

func TestRuleRevisionSafeBoundaryRecompileReacceptAndReplay(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 11, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)

	c := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "true")
	req, compiled1, cm1, mm1 := compileSnapshotRequest(t, ctx, c, "run-1", "verification rule tests before commit")
	if !strings.Contains(compiled1.Prompt, "pytest") || !manifestHasContextID(mm1, rev1.RevisionID) {
		t.Fatalf("initial compile missing rev1:\n%s", compiled1.Prompt)
	}
	snap1 := c.ActiveRuleSnapshot()

	// Add a task and record an in-progress attempt with a receipt.
	added := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "implement feature"}})
	taskID := added[0].ID
	c.taskTracker.TodoList().UpdateStatus(taskID, TaskInProgress, "")
	origReceipt := &ExecutionReceipt{
		RunID: "run-1", TaskID: taskID, Attempt: 1, ProducerID: "worker",
		MemoryManifest:  cloneMemoryInjectionManifest(mm1),
		ContextManifest: cloneContextInjectionManifest(&cm1),
	}
	if err := c.setAttemptReceipt(taskID, origReceipt); err != nil {
		t.Fatal(err)
	}

	rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-15*time.Minute))
	notif, created, err := c.NotifyRuleRevisionMismatch(ctx)
	if err != nil || !created {
		t.Fatalf("notify: %+v created=%v err=%v", notif, created, err)
	}
	confirmed, err := c.ConfirmRuleRevisionNotification(ctx, notif.NotificationID, "operator")
	if err != nil || confirmed.Status != RuleRevisionNotificationConfirmed {
		t.Fatalf("confirm: %+v err=%v", confirmed, err)
	}

	// Unsafe boundary: TaskInProgress and TaskVerifying must refuse apply with zero drift.
	for _, unsafeStatus := range []TaskStatus{TaskInProgress, TaskVerifying} {
		c.taskTracker.TodoList().UpdateStatus(taskID, unsafeStatus, "")
		if _, applied, err := c.ApplyConfirmedRuleRevisionAtSafeBoundary(ctx, req, "done"); !errors.Is(err, ErrRuleRevisionUnsafeBoundary) || applied {
			t.Fatalf("unsafe apply (%s) = applied=%v err=%v, want ErrRuleRevisionUnsafeBoundary", unsafeStatus, applied, err)
		}
		if active := c.ActiveRuleSnapshot(); active == nil || active.SnapshotID != snap1.SnapshotID {
			t.Fatalf("unsafe boundary mutated snapshot at %s: %+v", unsafeStatus, active)
		}
	}

	// Move task to completed (safe boundary). Completed task must stay untouched.
	c.taskTracker.TodoList().UpdateStatus(taskID, TaskDone, "")
	res, applied, err := c.ApplyConfirmedRuleRevisionAtSafeBoundary(ctx, req, "verified answer")
	if err != nil || !applied || res == nil {
		t.Fatalf("safe-boundary apply = %+v applied=%v err=%v", res, applied, err)
	}
	if res.Snapshot.Generation != 2 || res.Snapshot.Bindings[0].RevisionID != rev2.RevisionID {
		t.Fatalf("unexpected applied snapshot: %+v", res.Snapshot)
	}
	if !strings.Contains(res.Compiled.Prompt, "unittest") || strings.Contains(res.Compiled.Prompt, "pytest") {
		t.Fatalf("recompiled prompt did not switch to rev2:\n%s", res.Compiled.Prompt)
	}
	if res.Acceptance == nil || res.Acceptance.State != AcceptancePassed || res.AcceptanceError != nil {
		t.Fatalf("expected real acceptance pass, got %+v err=%v", res.Acceptance, res.AcceptanceError)
	}
	if !slices.Equal(res.RetainedCompletedTaskIDs, []string{taskID}) {
		t.Fatalf("retained completed tasks = %v, want [%s]", res.RetainedCompletedTaskIDs, taskID)
	}
	if res.ContextManifest.RequestID == cm1.RequestID {
		t.Fatalf("recompile reused consumed request id %s", cm1.RequestID)
	}
	if res.ContextManifest.ModelCalled || res.ContextManifest.Outcome != "prepared" {
		t.Fatalf("recompile manifest = called:%v outcome:%q, want prepared", res.ContextManifest.ModelCalled, res.ContextManifest.Outcome)
	}
	original := coordinatorManifestByRequestID(t, c.SessionData(), cm1.RequestID)
	if !original.ModelCalled || original.Outcome != "model_call" {
		t.Fatalf("original manifest was replaced: called:%v outcome:%q", original.ModelCalled, original.Outcome)
	}
	if !contextManifestIncludes(&original, rev1.RevisionID) || contextManifestIncludes(&original, rev2.RevisionID) {
		t.Fatalf("original manifest no longer records the consumed rule set")
	}
	if !contextManifestIncludes(&res.ContextManifest, rev2.RevisionID) || contextManifestIncludes(&res.ContextManifest, rev1.RevisionID) {
		t.Fatalf("recompiled manifest does not record the applied rule set")
	}
	if item := c.todoItemByID(taskID); item == nil || item.Status != TaskDone {
		t.Fatalf("completed task was altered: %+v", item)
	}
	// Historical exposure event for rev1, task receipt, and SQLite rev1 stay replayable.
	if got := countEventType(t, workspace, EventMemoryRetrieved); got < 2 {
		t.Fatalf("expected historical + recompiled memory_retrieved events, got %d", got)
	}
	ro, err := contextstore.OpenSQLiteReadOnly(filepath.Join(workspace, "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	replayedRev1, err := ro.GetRuleRevisionScoped(ctx, rev1.RevisionID, contextstore.ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || replayedRev1.Content != rev1.Content || replayedRev1.ContentHash != rev1.ContentHash {
		t.Fatalf("replay rev1 failed: %+v err=%v", replayedRev1, err)
	}
	assertRuleRevisionProjectionMatchesEvents(t, workspace, c.SessionData())
}

func TestRuleRevisionRestartPointsAndDuplicateNotifications(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)

	// 1. Bind rev1, revise to rev2, restart BEFORE notification.
	c1 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "true")
	req, _, _, _ := compileSnapshotRequest(t, ctx, c1, "run-1", "verification rule tests before commit")
	snap1 := c1.ActiveRuleSnapshot()
	rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-15*time.Minute))

	c2 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "true")
	if got := c2.ActiveRuleSnapshot(); got == nil || got.SnapshotID != snap1.SnapshotID {
		t.Fatalf("restart before notify lost snapshot: %+v", got)
	}
	_, compiledBeforeNotify, _, _ := compileSnapshotRequest(t, ctx, c2, "run-1", "verification rule tests before commit")
	if !strings.Contains(compiledBeforeNotify.Prompt, "pytest") || strings.Contains(compiledBeforeNotify.Prompt, "unittest") {
		t.Fatalf("restart before notify drifted:\n%s", compiledBeforeNotify.Prompt)
	}

	// 2. Notify, restart AFTER notification before confirmation; duplicate notify is no-op.
	notif, created, err := c2.NotifyRuleRevisionMismatch(ctx)
	if err != nil || !created {
		t.Fatalf("notify: %+v created=%v err=%v", notif, created, err)
	}
	c3 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "true")
	notifDup, createdDup, err := c3.NotifyRuleRevisionMismatch(ctx)
	if err != nil || createdDup || notifDup.NotificationID != notif.NotificationID || notifDup.Status != RuleRevisionNotificationPending {
		t.Fatalf("restart duplicate notify = %+v created=%v err=%v", notifDup, createdDup, err)
	}
	if got := countEventType(t, workspace, EventRuleRevisionNotified); got != 1 {
		t.Fatalf("notify event count after restart = %d, want 1", got)
	}

	// 3. Confirm, restart AFTER confirmation before apply; apply succeeds idempotently.
	if _, err := c3.ConfirmRuleRevisionNotification(ctx, notif.NotificationID, "operator"); err != nil {
		t.Fatal(err)
	}
	c4 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "true")
	if _, err := c4.ConfirmRuleRevisionNotification(ctx, notif.NotificationID, "operator"); err != nil {
		t.Fatalf("idempotent confirm after restart failed: %v", err)
	}
	if active := c4.ActiveRuleSnapshot(); active == nil || active.SnapshotID != snap1.SnapshotID {
		t.Fatalf("confirmation alone mutated snapshot: %+v", active)
	}
	res, applied, err := c4.ApplyConfirmedRuleRevisionAtSafeBoundary(ctx, req, "ok")
	if err != nil || !applied || res.Snapshot.Bindings[0].RevisionID != rev2.RevisionID {
		t.Fatalf("apply after restart failed: %+v applied=%v err=%v", res, applied, err)
	}

	// 4. Restart AFTER apply; snapshot stays generation 2 and second apply is no-op.
	c5 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "true")
	if active := c5.ActiveRuleSnapshot(); active == nil || active.Generation != 2 || active.Bindings[0].RevisionID != rev2.RevisionID {
		t.Fatalf("restart after apply lost gen 2 snapshot: %+v", active)
	}
	if _, appliedAgain, err := c5.ApplyConfirmedRuleRevisionAtSafeBoundary(ctx, req, "ok"); err != nil || appliedAgain {
		t.Fatalf("second apply after restart = applied=%v err=%v, want false/nil", appliedAgain, err)
	}
	assertRuleRevisionProjectionMatchesEvents(t, workspace, c5.SessionData())
}

func TestRuleRevisionNewInvocationRebindsAfterRuleChange(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 14, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)

	c1 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
	_, compiled1, _, _ := compileSnapshotRequest(t, ctx, c1, "run-1", "verification rule tests before commit")
	if !strings.Contains(compiled1.Prompt, "pytest") {
		t.Fatalf("initial invocation missing rev1 pytest:\n%s", compiled1.Prompt)
	}
	rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-15*time.Minute))

	// A new non-resume invocation in the same workspace must bind the live
	// effective rules instead of reusing the previous invocation's snapshot.
	c2 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-2", "")
	_, compiled2, _, mm2 := compileSnapshotRequest(t, ctx, c2, "run-2", "verification rule tests before commit")
	if !strings.Contains(compiled2.Prompt, "unittest") || strings.Contains(compiled2.Prompt, "pytest") || !manifestHasContextID(mm2, rev2.RevisionID) {
		t.Fatalf("new invocation reused the prior snapshot:\n%s", compiled2.Prompt)
	}
	if snap := c2.ActiveRuleSnapshot(); snap == nil || snap.RunID != "run-2" || snap.Generation != 2 || snap.Bindings[0].RevisionID != rev2.RevisionID {
		t.Fatalf("new invocation did not bind rev2: %+v", snap)
	}

	_ = appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev2.RevisionID, "verification rule: run tests with unittest2 before commit", "pr-3", baseTime.Add(-5*time.Minute))
	c3 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-3", "")
	_, compiled3, _, _ := compileSnapshotRequest(t, WithSessionResume(ctx), c3, "run-3", "verification rule tests before commit")
	if !strings.Contains(compiled3.Prompt, "unittest before commit") || strings.Contains(compiled3.Prompt, "unittest2") {
		t.Fatalf("resume did not retain the interrupted invocation's snapshot:\n%s", compiled3.Prompt)
	}
}

func TestRuleRevisionRejectedNotificationStaysRejectedAcrossRuns(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 15, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)

	c1 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
	_, _, _, _ = compileSnapshotRequest(t, ctx, c1, "run-1", "verification rule tests before commit")
	_ = appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-15*time.Minute))
	notif, created, err := c1.NotifyRuleRevisionMismatch(ctx)
	if err != nil || !created {
		t.Fatalf("notify: %+v created=%v err=%v", notif, created, err)
	}
	if _, err := c1.RejectRuleRevisionNotification(ctx, notif.NotificationID, "operator", "finish current run first"); err != nil {
		t.Fatalf("reject: %v", err)
	}

	c2 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-2", "")
	resumeCtx := WithSessionResume(ctx)
	_, _, _, _ = compileSnapshotRequest(t, resumeCtx, c2, "run-2", "verification rule tests before commit")
	dup, createdDup, err := c2.NotifyRuleRevisionMismatch(resumeCtx)
	if err != nil || createdDup || dup == nil || dup.NotificationID != notif.NotificationID || dup.Status != RuleRevisionNotificationRejected {
		t.Fatalf("rejected notification was re-notified after resume: %+v created=%v err=%v", dup, createdDup, err)
	}
	if got := countEventType(t, workspace, EventRuleRevisionNotified); got != 1 {
		t.Fatalf("rule_revision_notified event count after resume = %d, want 1", got)
	}

	c3 := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-3", "")
	_, compiled3, _, _ := compileSnapshotRequest(t, ctx, c3, "run-3", "verification rule tests before commit")
	if !strings.Contains(compiled3.Prompt, "unittest") || strings.Contains(compiled3.Prompt, "pytest") {
		t.Fatalf("fresh invocation did not bind rev2 after rejection:\n%s", compiled3.Prompt)
	}
	if mismatch, _, err := c3.NotifyRuleRevisionMismatch(ctx); err != nil || mismatch != nil {
		t.Fatalf("fresh invocation reported a stale mismatch: %+v err=%v", mismatch, err)
	}
}

func TestRuleRevisionPinnedSnapshotFiltersSessionRuleProjection(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 16, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, _, _ := setupRuleSnapshotFixture(t, baseTime)

	c := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
	if err := c.mutateSessionData(func(*SessionData) error { return nil }); err != nil {
		t.Fatal(err)
	}
	sessionScope := c.contextScope()
	revSession := appendApprovedRevision(t, ctx, repo, sessionScope, "rule.session-tests", "", "verification rule: PRIOR_SESSION_RULE_ALPHA before commit", "session-1", baseTime.Add(-45*time.Minute))
	_, compiled1, _, _ := compileSnapshotRequest(t, ctx, c, "run-1", "session rule checks")
	if !strings.Contains(compiled1.Prompt, "PRIOR_SESSION_RULE_ALPHA") || strings.Count(compiled1.Prompt, "PRIOR_SESSION_RULE_ALPHA") != 1 {
		t.Fatalf("pinned session rule was not injected exactly once:\n%s", compiled1.Prompt)
	}

	_ = appendApprovedRevision(t, ctx, repo, sessionScope, "rule.session-tests", revSession.RevisionID, "verification rule: UNCONFIRMED_SESSION_RULE_BETA before commit", "session-2", baseTime.Add(-5*time.Minute))
	_, compiled2, _, _ := compileSnapshotRequest(t, ctx, c, "run-1", "session rule checks")
	if !strings.Contains(compiled2.Prompt, "PRIOR_SESSION_RULE_ALPHA") || strings.Contains(compiled2.Prompt, "UNCONFIRMED_SESSION_RULE_BETA") {
		t.Fatalf("session projection bypassed the pinned snapshot:\n%s", compiled2.Prompt)
	}
	if active := c.ActiveRuleSnapshot(); active == nil || !slices.ContainsFunc(active.Bindings, func(b RuleRevisionBinding) bool { return b.RevisionID == revSession.RevisionID }) {
		t.Fatalf("session rule was not bound: %+v", active)
	}
}

func TestRuleRevisionCrossProjectIsolationAndCycleReset(t *testing.T) {
	baseTime := time.Date(2026, 4, 3, 13, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, otherScope, rev1 := setupRuleSnapshotFixture(t, baseTime)

	c := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
	_, _, _, _ = compileSnapshotRequest(t, ctx, c, "run-1", "verification rule tests before commit")
	snap1 := c.ActiveRuleSnapshot()

	// Append approved rule in other-project with the same RuleKey.
	otherRev := appendApprovedRevision(t, ctx, repo, otherScope, "rule.python-tests", "", "verification rule: run tests with other_project_runner", "other-1", baseTime.Add(-10*time.Minute))

	if mismatch, err := c.DetectRuleRevisionMismatch(ctx); err != nil || mismatch != nil {
		t.Fatalf("other-project revision triggered mismatch: %+v err=%v", mismatch, err)
	}

	// Inject a forged pending notification referencing other-project's revision; confirm must fail closed.
	forged := RuleRevisionNotification{
		NotificationID:  "rulenotif-forged",
		RunID:           "run-1",
		ProjectID:       scope.ProjectID,
		TeamID:          scope.TeamID,
		BoundSnapshotID: snap1.SnapshotID,
		BoundDigest:     snap1.Digest,
		TargetDigest:    computeRuleBindingsDigest(sortedRuleBindings([]contextstore.RuleRevision{otherRev})),
		TargetBindings:  sortedRuleBindings([]contextstore.RuleRevision{otherRev}),
		Status:          RuleRevisionNotificationPending,
		CreatedAt:       baseTime,
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		appendRuleRevisionNotification(sd, forged)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ConfirmRuleRevisionNotification(ctx, forged.NotificationID, "operator"); !errors.Is(err, ErrRuleRevisionScopeViolation) {
		t.Fatalf("cross-project confirm err = %v, want ErrRuleRevisionScopeViolation", err)
	}

	// Resetting workflow cycle clears ActiveRuleSnapshotID while keeping history.
	rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-5*time.Minute))
	if err := c.mutateSessionData(func(sd *SessionData) error {
		resetWorkflowCycleProjection(sd, "cycle-2", 0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if c.ActiveRuleSnapshot() != nil {
		t.Fatalf("expected ActiveRuleSnapshot cleared after workflow cycle reset")
	}
	snap2, err := c.EnsureInvocationRuleSnapshot(ctx)
	if err != nil || snap2 == nil || snap2.Generation != 2 || snap2.Bindings[0].RevisionID != rev2.RevisionID {
		t.Fatalf("new cycle did not bind latest rev2: %+v err=%v", snap2, err)
	}
	if got := len(c.SessionData().RuleRevisionSnapshots); got != 2 {
		t.Fatalf("expected both historical snapshots retained, got %d", got)
	}

	// Verify event payload validator rejects mismatched digest and unknown fields.
	badPayload, _ := json.Marshal(map[string]any{"snapshot_id": "x", "project_id": "p", "generation": 1, "digest": "wrong", "extra": true})
	badEvent := RunEvent{
		SchemaVersion: eventStoreSchemaVersion,
		ID:            "evt-bad",
		RunID:         "run-1",
		SessionID:     "sess-1",
		Actor:         "runtime",
		Timestamp:     baseTime.Format(time.RFC3339Nano),
		Type:          string(EventRuleRevisionSnapshotBound),
		Payload:       badPayload,
	}
	if err := ValidateEventPayload(badEvent); err == nil || !strings.Contains(err.Error(), "decode rule_revision_snapshot_bound payload") {
		t.Fatalf("expected strict decode error for unknown field, got %v", err)
	}

	// Verify empty/nil bindings digest round-trips identically through omitempty JSON.
	emptyBindings := sortedRuleBindings(nil)
	if emptyBindings != nil {
		t.Fatalf("expected nil for empty sortedRuleBindings, got %#v", emptyBindings)
	}
	emptySnap := InvocationRuleSnapshot{
		SnapshotID: "rulesnap-empty",
		RunID:      "run-empty",
		ProjectID:  scope.ProjectID,
		Generation: 1,
		Bindings:   []RuleRevisionBinding{},
		Digest:     computeRuleBindingsDigest([]RuleRevisionBinding{}),
		CreatedAt:  baseTime,
	}
	emptyPayload, err := json.Marshal(emptySnap)
	if err != nil {
		t.Fatal(err)
	}
	emptyEvent := RunEvent{
		SchemaVersion: eventStoreSchemaVersion,
		ID:            "evt-empty",
		RunID:         "run-empty",
		SessionID:     "sess-empty",
		Actor:         "runtime",
		Timestamp:     baseTime.Format(time.RFC3339Nano),
		Type:          string(EventRuleRevisionSnapshotBound),
		Payload:       emptyPayload,
	}
	if err := ValidateEventPayload(emptyEvent); err != nil {
		t.Fatalf("expected empty bindings snapshot to pass ValidateEventPayload: %v", err)
	}
}

// Every model-facing read, not only the routed projection, must honour the
// pinned snapshot after the operator rejects a newer revision.
func TestRuleRevisionRejectedUpdateStaysHiddenFromWorkerReads(t *testing.T) {
	for _, mode := range []agent.WorkerMemoryMode{agent.WorkerMemorySession, agent.WorkerMemoryPersistent} {
		t.Run(string(mode), func(t *testing.T) {
			baseTime := time.Date(2026, 4, 3, 17, 0, 0, 0, time.UTC)
			ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)
			c := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
			c.workerMemorySvc = NewWorkerMemoryService(repo, nil)
			compileSnapshotRequest(t, ctx, c, "run-1", "run tests before commit")

			rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-5*time.Minute))
			notice, _, err := c.NotifyRuleRevisionMismatch(ctx)
			if err != nil || notice == nil {
				t.Fatalf("notify = %+v, %v", notice, err)
			}
			if _, err := c.RejectRuleRevisionNotification(ctx, notice.NotificationID, "maintainer", "keep pytest"); err != nil {
				t.Fatal(err)
			}

			// A private record of the same worker must stay recallable.
			private := contextstore.ContextItem{
				Kind: contextstore.ContextSummary, Content: "private note: run tests from the repository root before commit",
				Scope:     resolveWorkerScope(c.contextScope(), &agent.AgentDef{MemoryID: "worker-1", Memory: agent.WorkerMemoryPolicy{Mode: mode}}, "main"),
				Source:    contextstore.SourceRef{Type: "worker_memory_session", Ref: "note"},
				Lifecycle: contextstore.LifecycleConfirmed,
			}
			if err := repo.Append(ctx, private); err != nil {
				t.Fatal(err)
			}
			def := &agent.AgentDef{MemoryID: "worker-1", Memory: agent.WorkerMemoryPolicy{Mode: mode, MaxItems: 5, MaxTokens: 1500}}
			req := semanticRouteRequest("run tests before commit")
			req.RunID = "run-1"
			req.AssignRequestID()
			bundle, err := c.recallWorkerMemory(ctx, def, req)
			if err != nil || bundle == nil {
				t.Fatalf("recall = %+v, %v", bundle, err)
			}
			var recalled strings.Builder
			for _, item := range bundle.Items {
				recalled.WriteString(item.Content + "\n")
			}
			if got := recalled.String(); strings.Contains(got, "unittest") || !strings.Contains(got, "private note") {
				t.Fatalf("worker recall = %q", got)
			}

			if item, _, err := c.GetAuthorizedContextItem(ctx, req, rev1.RevisionID); err != nil || !strings.Contains(item.Content, "pytest") {
				t.Fatalf("pinned revision = %q, %v", item.Content, err)
			}
			if item, _, err := c.GetAuthorizedContextItem(ctx, req, rev2.RevisionID); err == nil {
				t.Fatalf("rejected revision was returned: %q", item.Content)
			}
		})
	}
}

// A supplemental hit makes active query routing replace the routed selection.
// The pinned rule is no longer searchable once superseded and must survive it.
func TestRuleRevisionPinnedRuleSurvivesContextQuerySelection(t *testing.T) {
	for _, tc := range []struct {
		query  string
		memory agent.WorkerMemoryMode
	}{
		{"legacy", agent.WorkerMemoryPersistent},
		{"active", agent.WorkerMemoryOff},
		{"active", agent.WorkerMemorySession},
		{"active", agent.WorkerMemoryPersistent},
	} {
		t.Run(tc.query+"/"+string(tc.memory), func(t *testing.T) {
			baseTime := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)
			ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)
			c := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
			useQueryMode := func(c *Coordinator) {
				c.executionPolicy = &executionPolicyState{snapshot: &ExecutionPolicySnapshot{ContextQuery: contextQueryPolicyForMode(tc.query)}}
				c.workerMemorySvc = NewWorkerMemoryService(repo, nil)
			}
			useQueryMode(c)
			if err := repo.Append(ctx, contextstore.ContextItem{
				Kind: contextstore.ContextConvention, Content: "preserve backwards compatibility of the public API",
				Scope: scope, Source: contextstore.SourceRef{Type: "memory", Ref: "compat"},
				Lifecycle: contextstore.LifecycleConfirmed,
			}); err != nil {
				t.Fatal(err)
			}
			def := &agent.AgentDef{Name: "worker", MemoryID: "worker-1", Memory: agent.WorkerMemoryPolicy{Mode: tc.memory, MaxItems: 5, MaxTokens: 1500}}

			assertRules := func(c *Coordinator, runID, want, absent, wantID string) {
				t.Helper()
				req := semanticRouteRequest("run tests before commit")
				req.RunID, req.Constraints, req.AgentName = runID, "preserve backwards compatibility", def.Name
				req.AssignRequestID()
				queryCtx := c.withContextQueryPolicy(ctx)
				bundle, decisions, _, err := c.canonicalContextBundleForRequest(queryCtx, req)
				if err != nil {
					t.Fatal(err)
				}
				recalled, err := c.recallWorkerMemory(withContextQueryIdentity(queryCtx, req), def, req)
				if err != nil {
					t.Fatal(err)
				}
				compiled, err := c.compileWorkerContext(queryCtx, WorkerContextInput{Request: req, AgentDef: def, Goal: req.Goal, CanonicalMemory: bundle, WorkerMemory: recalled, ModelContext: ModelContextSpec{ContextWindow: 32000}})
				if err != nil {
					t.Fatal(err)
				}
				if tc.query == "active" && (compiled.Query == nil || querySourceAttribution(*compiled.Query, QuerySharedPersistent).Mode != QueryModeActive) {
					t.Fatalf("shared selection was not active: %+v", compiled.Query)
				}
				if strings.Count(compiled.Prompt, want) != 1 || strings.Contains(compiled.Prompt, absent) {
					t.Fatalf("want one %q and no %q:\n%s", want, absent, compiled.Prompt)
				}
				manifest, err := BuildContextInjectionManifest(req, compiled, decisions, def.Name, contextstore.EvaluationTime(ctx), c.session.Config.MemoryLearning)
				if err != nil {
					t.Fatal(err)
				}
				var rules []string
				for _, item := range manifest.Items {
					if item.Included && strings.HasPrefix(item.ID, "rev-") {
						rules = append(rules, item.ID)
					}
				}
				if len(rules) != 1 || rules[0] != wantID {
					t.Fatalf("included rules = %v, want %s", rules, wantID)
				}
			}

			assertRules(c, "run-1", "pytest", "unittest", rev1.RevisionID)
			rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-5*time.Minute))
			notice, _, err := c.NotifyRuleRevisionMismatch(ctx)
			if err != nil || notice == nil {
				t.Fatalf("notify = %+v, %v", notice, err)
			}
			if _, err := c.RejectRuleRevisionNotification(ctx, notice.NotificationID, "maintainer", "keep pytest"); err != nil {
				t.Fatal(err)
			}
			assertRules(c, "run-1", "pytest", "unittest", rev1.RevisionID)

			fresh := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-2", "")
			useQueryMode(fresh)
			assertRules(fresh, "run-2", "unittest", "pytest", rev2.RevisionID)
		})
	}
}
