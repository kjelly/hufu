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

	contextstore "github.com/kjelly/hufu/internal/context"
)

// A later model turn is a different request, so it gets its own manifest
// instead of replacing the one consumed before the revision.
const (
	sharedRuleGoal         = "verification rule tests before commit"
	sharedRuleFollowUpGoal = "run tests before commit"
)

// sharedRuleWorkerRecord is the per-worker outcome the scenario reports. It
// carries identities, digests and states only, never rule prose.
type sharedRuleWorkerRecord struct {
	Worker       string                         `json:"worker"`
	RunID        string                         `json:"run_id"`
	Generation   int                            `json:"generation"`
	RuleKey      string                         `json:"rule_key"`
	RevisionID   string                         `json:"revision_id"`
	Ordinal      int64                          `json:"ordinal"`
	ContentHash  string                         `json:"content_hash"`
	Notification RuleRevisionNotificationStatus `json:"notification,omitempty"`
	Acceptance   AcceptanceState                `json:"acceptance,omitempty"`
	Exposed      []string                       `json:"exposed_revision_ids"`
	Recovery     string                         `json:"recovery"`
}

// sharedRuleWorker is one invocation with its own workspace, run and event
// journal. All workers read the same canonical rule repository.
type sharedRuleWorker struct {
	name       string
	runID      string
	workspace  string
	acceptance string
	c          *Coordinator
}

func (w *sharedRuleWorker) start(t *testing.T, repo *contextstore.SQLiteRepository, scope contextstore.Scope) {
	t.Helper()
	w.c = newRuleSnapshotCoordinator(t, w.workspace, repo, scope, w.runID, w.acceptance)
}

// restart checkpoints the worker, drops the live coordinator and rebuilds it,
// task ledger included, from what is on disk.
func (w *sharedRuleWorker) restart(t *testing.T, repo *contextstore.SQLiteRepository, scope contextstore.Scope) {
	t.Helper()
	w.c.saveCheckpoint()
	if es := w.c.eventStore; es != nil {
		_ = es.Close()
	}
	w.start(t, repo, scope)
	if checkpoint := LoadSession(w.workspace); checkpoint != nil {
		w.c.taskTracker.TodoList().Restore(checkpoint.Tasks)
	}
}

// recovery compares the checkpoint with a replay of the event journal.
func (w *sharedRuleWorker) recovery(t *testing.T) string {
	t.Helper()
	checkpoint := LoadSession(w.workspace)
	es, err := OpenEventStore(w.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()
	events, err := es.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint == nil || compareRuleRevisionProjection(checkpoint, ReduceToSessionData(events)) != nil {
		return "diverged"
	}
	return "replayed"
}

// assertContext compiles the worker's context and checks which revision it
// carries in the prompt and in the memory manifest.
func (w *sharedRuleWorker) assertContext(t *testing.T, ctx context.Context, stage, goal string, want, absent contextstore.RuleRevision) (ContextRequest, ContextInjectionManifest, *MemoryInjectionManifest) {
	t.Helper()
	req, compiled, cm, mm := compileSnapshotRequest(t, ctx, w.c, w.runID, goal)
	if !strings.Contains(compiled.Prompt, want.Content) || strings.Contains(compiled.Prompt, absent.Content) {
		t.Fatalf("%s %s: prompt does not carry only ordinal %d", w.name, stage, want.Ordinal)
	}
	if !manifestHasContextID(mm, want.RevisionID) || manifestHasContextID(mm, absent.RevisionID) {
		t.Fatalf("%s %s: memory manifest does not carry only %s", w.name, stage, want.RevisionID)
	}
	return req, cm, mm
}

func (w *sharedRuleWorker) assertPinned(t *testing.T, stage string, generation int, want contextstore.RuleRevision) InvocationRuleSnapshot {
	t.Helper()
	snap := w.c.ActiveRuleSnapshot()
	if snap == nil || snap.RunID != w.runID || snap.Generation != generation || len(snap.Bindings) != 1 ||
		snap.Bindings[0].RevisionID != want.RevisionID || snap.Bindings[0].ContentHash != want.ContentHash {
		t.Fatalf("%s %s: snapshot = %+v, want generation %d on %s", w.name, stage, snap, generation, want.RevisionID)
	}
	return *snap
}

// assertReadable checks the authorized by-ID read against the pinned snapshot.
func (w *sharedRuleWorker) assertReadable(t *testing.T, ctx context.Context, stage string, readable, hidden contextstore.RuleRevision) {
	t.Helper()
	req := semanticRouteRequest(sharedRuleGoal)
	req.RunID = w.runID
	req.AssignRequestID()
	if item, _, err := w.c.GetAuthorizedContextItem(ctx, req, readable.RevisionID); err != nil || item.Content != readable.Content {
		t.Fatalf("%s %s: pinned revision %s unreadable: %v", w.name, stage, readable.RevisionID, err)
	}
	if _, _, err := w.c.GetAuthorizedContextItem(ctx, req, hidden.RevisionID); err == nil {
		t.Fatalf("%s %s: revision %s outside the snapshot was returned", w.name, stage, hidden.RevisionID)
	}
}

// exposedRevisions returns the rule revisions the worker's durable journal
// records as exposed to a model, in sorted order.
func (w *sharedRuleWorker) exposedRevisions(t *testing.T, known ...contextstore.RuleRevision) []string {
	t.Helper()
	es, err := OpenEventStore(w.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()
	events, err := es.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	var exposed []string
	for _, ev := range events {
		if ev.Type != string(EventMemoryRetrieved) {
			continue
		}
		var payload memoryEventPayload
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			t.Fatalf("%s: decode %s payload: %v", w.name, ev.Type, err)
		}
		for _, rev := range known {
			if payload.ContextItemID != rev.RevisionID {
				continue
			}
			if payload.ContentHash != rev.ContentHash {
				t.Fatalf("%s: exposure of %s records hash %q, want %q", w.name, rev.RevisionID, payload.ContentHash, rev.ContentHash)
			}
			if !slices.Contains(exposed, rev.RevisionID) {
				exposed = append(exposed, rev.RevisionID)
			}
		}
	}
	slices.Sort(exposed)
	return exposed
}

func (w *sharedRuleWorker) record(t *testing.T, known ...contextstore.RuleRevision) sharedRuleWorkerRecord {
	t.Helper()
	snap := w.c.ActiveRuleSnapshot()
	if snap == nil || len(snap.Bindings) != 1 {
		t.Fatalf("%s: no single-rule snapshot to record: %+v", w.name, snap)
	}
	rec := sharedRuleWorkerRecord{
		Worker: w.name, RunID: w.runID, Generation: snap.Generation,
		RuleKey: snap.Bindings[0].RuleKey, RevisionID: snap.Bindings[0].RevisionID,
		Ordinal: snap.Bindings[0].Ordinal, ContentHash: snap.Bindings[0].ContentHash,
		Exposed: w.exposedRevisions(t, known...), Recovery: w.recovery(t),
	}
	if notifications := w.c.SessionData().RuleRevisionNotifications; len(notifications) > 0 {
		last := notifications[len(notifications)-1]
		rec.Notification, rec.Acceptance = last.Status, last.AcceptanceState
	}
	return rec
}

// assertTaskEvidence checks that the restored task is still done and that its
// receipt still names the revision the task actually consumed.
func (w *sharedRuleWorker) assertTaskEvidence(t *testing.T, stage, taskID string, consumed, successor contextstore.RuleRevision) {
	t.Helper()
	item := w.c.todoItemByID(taskID)
	if item == nil || item.Status != TaskDone || len(item.ExecutionReceipts) != 1 {
		t.Fatalf("%s %s: restored task = %+v, want done with one receipt", w.name, stage, item)
	}
	receipt := item.ExecutionReceipts[0]
	if !manifestHasContextID(receipt.MemoryManifest, consumed.RevisionID) || manifestHasContextID(receipt.MemoryManifest, successor.RevisionID) ||
		!contextManifestIncludes(receipt.ContextManifest, consumed.RevisionID) || contextManifestIncludes(receipt.ContextManifest, successor.RevisionID) {
		t.Fatalf("%s %s: task receipt no longer records only %s", w.name, stage, consumed.RevisionID)
	}
}

// assertOriginalEvidence re-opens the worker's durable state and checks that
// the context consumed before the revision can still be verified: the consumed
// manifest, the first snapshot's binding, and the immutable revision row.
func (w *sharedRuleWorker) assertOriginalEvidence(t *testing.T, ctx context.Context, repoPath string, scope contextstore.Scope, requestID string, original, successor contextstore.RuleRevision) {
	t.Helper()
	checkpoint := LoadSession(w.workspace)
	if checkpoint == nil {
		t.Fatalf("%s: no checkpoint to replay", w.name)
	}
	manifest := coordinatorManifestByRequestID(t, checkpoint, requestID)
	if !manifest.ModelCalled || !contextManifestIncludes(&manifest, original.RevisionID) || contextManifestIncludes(&manifest, successor.RevisionID) {
		t.Fatalf("%s: consumed manifest %s no longer records only %s", w.name, requestID, original.RevisionID)
	}
	if len(checkpoint.RuleRevisionSnapshots) == 0 {
		t.Fatalf("%s: checkpoint lost the rule snapshots", w.name)
	}
	first := checkpoint.RuleRevisionSnapshots[0]
	if first.Generation != 1 || len(first.Bindings) != 1 || first.Bindings[0].RevisionID != original.RevisionID {
		t.Fatalf("%s: first snapshot = %+v, want generation 1 on %s", w.name, first, original.RevisionID)
	}
	ro, err := contextstore.OpenSQLiteReadOnly(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	stored, err := ro.GetRuleRevisionScoped(ctx, original.RevisionID, contextstore.ScopedReadOptions{Scope: scope, IncludeContent: true})
	if err != nil || stored.Content != original.Content || stored.ContentHash != first.Bindings[0].ContentHash {
		t.Fatalf("%s: stored %s does not match its binding: %v", w.name, original.RevisionID, err)
	}
	assertRuleRevisionProjectionMatchesEvents(t, w.workspace, checkpoint)
}

// Three invocations share one rule. The reviser appends a successor and then
// rejects it for its own run, the holder confirms it at a safe boundary, and
// the newcomer starts after the revision.
func TestRuleRevisionSharedWorkersIsolateVersionsAndReplay(t *testing.T) {
	baseTime := time.Date(2026, 4, 4, 9, 0, 0, 0, time.UTC)
	ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)
	repoPath := filepath.Join(workspace, "context.sqlite")

	holder := &sharedRuleWorker{name: "holder", runID: "run-holder", workspace: workspace, acceptance: "true"}
	reviser := &sharedRuleWorker{name: "reviser", runID: "run-reviser", workspace: t.TempDir()}
	newcomer := &sharedRuleWorker{name: "newcomer", runID: "run-newcomer", workspace: t.TempDir()}

	// Both running workers consume the first revision.
	holder.start(t, repo, scope)
	reviser.start(t, repo, scope)
	holderReq, holderManifest, holderMemory := holder.assertContext(t, ctx, "initial", sharedRuleGoal, rev1, contextstore.RuleRevision{Content: "unittest"})
	reviserReq, _, _ := reviser.assertContext(t, ctx, "initial", sharedRuleGoal, rev1, contextstore.RuleRevision{Content: "unittest"})
	holderSnap := holder.assertPinned(t, "initial", 1, rev1)
	reviserSnap := reviser.assertPinned(t, "initial", 1, rev1)

	// The holder has a task in flight whose receipt carries that context.
	taskID := holder.c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "implement feature"}})[0].ID
	holder.c.taskTracker.TodoList().UpdateStatus(taskID, TaskInProgress, "")
	if err := holder.c.setAttemptReceipt(taskID, &ExecutionReceipt{
		RunID: holder.runID, TaskID: taskID, Attempt: 1, ProducerID: "worker",
		MemoryManifest:  cloneMemoryInjectionManifest(holderMemory),
		ContextManifest: cloneContextInjectionManifest(&holderManifest),
	}); err != nil {
		t.Fatal(err)
	}

	// The reviser's work lands a successor revision in the shared repository.
	rev2 := appendApprovedRevision(t, ctx, repo, scope, rev1.RuleKey, rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-30*time.Minute))

	// A worker started after the revision sees only the effective revision.
	newcomer.start(t, repo, scope)
	newcomer.assertContext(t, ctx, "initial", sharedRuleGoal, rev2, rev1)
	newcomer.assertPinned(t, "initial", 1, rev2)
	newcomer.assertReadable(t, ctx, "initial", rev2, rev1)
	if mismatch, created, err := newcomer.c.NotifyRuleRevisionMismatch(ctx); err != nil || mismatch != nil || created {
		t.Fatalf("newcomer reported a mismatch: %+v created=%v err=%v", mismatch, created, err)
	}

	// Both older workers receive the same content-free diff and do not drift.
	notices := map[string]*RuleRevisionNotification{}
	for _, w := range []*sharedRuleWorker{holder, reviser} {
		notice, created, err := w.c.NotifyRuleRevisionMismatch(ctx)
		if err != nil || !created || notice == nil || notice.Status != RuleRevisionNotificationPending || len(notice.Diffs) != 1 {
			t.Fatalf("%s notify = %+v created=%v err=%v", w.name, notice, created, err)
		}
		if diff := notice.Diffs[0]; diff.Kind != RuleRevisionUpdated || diff.FromRevisionID != rev1.RevisionID || diff.ToRevisionID != rev2.RevisionID || diff.ToHash != rev2.ContentHash {
			t.Fatalf("%s diff = %+v", w.name, diff)
		}
		notices[w.name] = notice
		w.assertContext(t, ctx, "unconfirmed", sharedRuleGoal, rev1, rev2)
		w.assertPinned(t, "unconfirmed", 1, rev1)
		w.assertReadable(t, ctx, "unconfirmed", rev1, rev2)
	}

	// Reject control: the reviser keeps the first revision for this run.
	if rejected, err := reviser.c.RejectRuleRevisionNotification(ctx, notices["reviser"].NotificationID, "operator", "finish current run first"); err != nil || rejected.Status != RuleRevisionNotificationRejected {
		t.Fatalf("reviser reject = %+v err=%v", rejected, err)
	}

	// The holder confirms. Nothing changes until its task leaves the unsafe states.
	if confirmed, err := holder.c.ConfirmRuleRevisionNotification(ctx, notices["holder"].NotificationID, "operator"); err != nil || confirmed.Status != RuleRevisionNotificationConfirmed {
		t.Fatalf("holder confirm = %+v err=%v", confirmed, err)
	}
	if _, applied, err := holder.c.ApplyConfirmedRuleRevisionAtSafeBoundary(ctx, holderReq, "done"); !errors.Is(err, ErrRuleRevisionUnsafeBoundary) || applied {
		t.Fatalf("holder apply with a task in progress: applied=%v err=%v", applied, err)
	}
	holder.assertContext(t, ctx, "confirmed, task in progress", sharedRuleGoal, rev1, rev2)
	holder.assertPinned(t, "confirmed, task in progress", 1, rev1)

	// The task finishes, then every worker restarts before the holder applies
	// the confirmed revision. Confirmation alone has changed nothing.
	holder.c.taskTracker.TodoList().UpdateStatus(taskID, TaskDone, "")
	for _, w := range []*sharedRuleWorker{holder, reviser, newcomer} {
		w.restart(t, repo, scope)
	}
	holder.assertPinned(t, "restart before apply", 1, rev1)
	holder.assertContext(t, ctx, "restart before apply", sharedRuleGoal, rev1, rev2)
	holder.assertTaskEvidence(t, "restart before apply", taskID, rev1, rev2)

	// Safe boundary: recompile on the successor and run acceptance again.
	res, applied, err := holder.c.ApplyConfirmedRuleRevisionAtSafeBoundary(ctx, holderReq, "verified answer")
	if err != nil || !applied || res == nil {
		t.Fatalf("holder apply = %+v applied=%v err=%v", res, applied, err)
	}
	if res.Acceptance == nil || res.Acceptance.State != AcceptancePassed || res.AcceptanceError != nil {
		t.Fatalf("holder re-acceptance = %+v err=%v", res.Acceptance, res.AcceptanceError)
	}
	if !slices.Equal(res.RetainedCompletedTaskIDs, []string{taskID}) {
		t.Fatalf("holder retained completed tasks = %v, want [%s]", res.RetainedCompletedTaskIDs, taskID)
	}
	if res.ContextManifest.RequestID == holderManifest.RequestID || !contextManifestIncludes(&res.ContextManifest, rev2.RevisionID) || contextManifestIncludes(&res.ContextManifest, rev1.RevisionID) {
		t.Fatalf("holder recompiled manifest %s does not record only %s", res.ContextManifest.RequestID, rev2.RevisionID)
	}

	// Restart again and replay each worker from its own durable state.
	for _, w := range []*sharedRuleWorker{holder, reviser, newcomer} {
		w.restart(t, repo, scope)
	}
	holder.assertPinned(t, "replay", 2, rev2)
	holder.assertContext(t, ctx, "replay", sharedRuleFollowUpGoal, rev2, rev1)
	holder.assertReadable(t, ctx, "replay", rev2, rev1)
	if _, appliedAgain, err := holder.c.ApplyConfirmedRuleRevisionAtSafeBoundary(ctx, holderReq, "verified answer"); err != nil || appliedAgain {
		t.Fatalf("holder second apply after restart: applied=%v err=%v", appliedAgain, err)
	}
	holder.assertOriginalEvidence(t, ctx, repoPath, scope, holderManifest.RequestID, rev1, rev2)
	holder.assertTaskEvidence(t, "replay", taskID, rev1, rev2)

	reviser.assertPinned(t, "replay", 1, rev1)
	reviser.assertContext(t, ctx, "replay", sharedRuleFollowUpGoal, rev1, rev2)
	reviser.assertReadable(t, ctx, "replay", rev1, rev2)
	if dup, created, err := reviser.c.NotifyRuleRevisionMismatch(ctx); err != nil || created || dup == nil || dup.NotificationID != notices["reviser"].NotificationID || dup.Status != RuleRevisionNotificationRejected {
		t.Fatalf("reviser re-notified after restart: %+v created=%v err=%v", dup, created, err)
	}
	if _, err := reviser.c.ConfirmRuleRevisionNotification(ctx, notices["reviser"].NotificationID, "operator"); !errors.Is(err, ErrRuleRevisionDecisionConflict) {
		t.Fatalf("reviser confirm after reject err = %v, want ErrRuleRevisionDecisionConflict", err)
	}
	if active := reviser.c.ActiveRuleSnapshot(); active == nil || active.SnapshotID != reviserSnap.SnapshotID {
		t.Fatalf("reviser snapshot changed after rejection: %+v", active)
	}
	reviser.assertOriginalEvidence(t, ctx, repoPath, scope, reviserReq.RequestID, rev1, rev2)

	newcomer.assertPinned(t, "replay", 1, rev2)
	newcomer.assertContext(t, ctx, "replay", sharedRuleFollowUpGoal, rev2, rev1)
	assertRuleRevisionProjectionMatchesEvents(t, newcomer.workspace, newcomer.c.SessionData())

	// The holder's first snapshot is retained beside the applied one.
	if snaps := holder.c.SessionData().RuleRevisionSnapshots; len(snaps) != 2 || snaps[0].SnapshotID != holderSnap.SnapshotID || snaps[1].NotificationID != notices["holder"].NotificationID {
		t.Fatalf("holder snapshot history = %+v", snaps)
	}

	want := []sharedRuleWorkerRecord{
		{Worker: "holder", RunID: "run-holder", Generation: 2, RuleKey: rev1.RuleKey, RevisionID: rev2.RevisionID, Ordinal: rev2.Ordinal, ContentHash: rev2.ContentHash,
			Notification: RuleRevisionNotificationApplied, Acceptance: AcceptancePassed, Exposed: sortedRevisionIDs(rev1, rev2), Recovery: "replayed"},
		{Worker: "reviser", RunID: "run-reviser", Generation: 1, RuleKey: rev1.RuleKey, RevisionID: rev1.RevisionID, Ordinal: rev1.Ordinal, ContentHash: rev1.ContentHash,
			Notification: RuleRevisionNotificationRejected, Exposed: []string{rev1.RevisionID}, Recovery: "replayed"},
		{Worker: "newcomer", RunID: "run-newcomer", Generation: 1, RuleKey: rev1.RuleKey, RevisionID: rev2.RevisionID, Ordinal: rev2.Ordinal, ContentHash: rev2.ContentHash,
			Exposed: []string{rev2.RevisionID}, Recovery: "replayed"},
	}
	var got []sharedRuleWorkerRecord
	for _, w := range []*sharedRuleWorker{holder, reviser, newcomer} {
		got = append(got, w.record(t, rev1, rev2))
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("worker records:\n got %s\nwant %s", gotJSON, wantJSON)
	}
	t.Logf("worker records: %s", gotJSON)

	// Neither the record nor any worker's rule-revision state holds rule prose.
	assertNoRuleProse(t, "worker records", gotJSON, rev1, rev2)
	for _, w := range []*sharedRuleWorker{holder, reviser, newcomer} {
		sd := w.c.SessionData()
		state, err := json.Marshal([]any{sd.RuleRevisionSnapshots, sd.RuleRevisionNotifications})
		if err != nil {
			t.Fatal(err)
		}
		assertNoRuleProse(t, w.name+" rule revision checkpoint", state, rev1, rev2)
		es, err := OpenEventStore(w.workspace)
		if err != nil {
			t.Fatal(err)
		}
		events, err := es.ReadEvents()
		_ = es.Close()
		if err != nil {
			t.Fatal(err)
		}
		journal, err := json.Marshal(events)
		if err != nil {
			t.Fatal(err)
		}
		assertNoRuleProse(t, w.name+" event journal", journal, rev1, rev2)
	}
}

func sortedRevisionIDs(revs ...contextstore.RuleRevision) []string {
	ids := make([]string, 0, len(revs))
	for _, rev := range revs {
		ids = append(ids, rev.RevisionID)
	}
	slices.Sort(ids)
	return ids
}

func assertNoRuleProse(t *testing.T, label string, raw []byte, revs ...contextstore.RuleRevision) {
	t.Helper()
	for _, rev := range revs {
		if strings.Contains(string(raw), rev.Content) {
			t.Fatalf("%s contains the content of %s", label, rev.RevisionID)
		}
	}
}
