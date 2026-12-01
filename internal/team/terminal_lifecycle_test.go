package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

type delayedExperienceProcessor struct{ delay time.Duration }

func (p delayedExperienceProcessor) Prepare(context.Context, RunFinalizationInput) error {
	time.Sleep(p.delay)
	return nil
}

func (delayedExperienceProcessor) Finalize(context.Context, RunFinalizationInput, CompletionGateDecision) error {
	return nil
}

func TestEventStoreAppendPersistedContextCancelsWhileBlocked(t *testing.T) {
	t.Parallel()
	store, err := NewEventStore(t.TempDir(), "run-blocked", "session-blocked")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	store.lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = store.AppendPersistedContext(ctx, RunEvent{Type: "run_started", Actor: "test", Payload: []byte(`{"ok":true}`)})
	store.release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked append error = %v, want context deadline", err)
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("blocked append wrote %d events", len(events))
	}
}

func TestTerminalLifecycleNormalEmergencyRacePublishesOneCanonicalEvent(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-race", "session-race")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := &Coordinator{
		eventStore:             store,
		executionRunID:         "run-race",
		terminalLifecycleRunID: "run-race",
		session:                &TeamSession{Workspace: workspace},
		sessionData:            NewSession(),
	}
	c.terminalLifecycleDone = make(chan struct{})
	c.terminalLifecyclePrepareDone = make(chan struct{})
	normal := &RunResult{RunID: "run-race", Outcome: RunOutcomeFailed, StopReason: StopReasonRunFailed, ExitCode: 1}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		candidate, elected := c.electTerminalCandidate(normal)
		if elected {
			c.prepareTerminalResult(candidate)
			c.finishTerminalPreparation()
		}
		_, _ = c.commitTerminalLifecycle(context.Background(), candidate)
	}()
	go func() {
		defer wg.Done()
		_ = c.EmergencyFinalizeRun(context.Background())
	}()
	wg.Wait()

	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	finished := 0
	for _, event := range events {
		if event.Type == "run_finished" {
			finished++
		}
	}
	if finished != 1 {
		t.Fatalf("run_finished count = %d, want exactly one", finished)
	}
	if c.LastRunResult() != c.terminalCandidate() {
		t.Fatal("LastRunResult is not the elected business pointer")
	}
	if c.LastRunResult() == nil || c.LastRunResult().RunID != "run-race" {
		t.Fatalf("canonical result = %#v", c.LastRunResult())
	}
}

func TestSetWrapUpPersistsOneRunBoundCheckpointAndEvent(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-wrap", "session-wrap")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := &Coordinator{
		eventStore: store, executionRunID: "run-wrap", terminalLifecycleRunID: "run-wrap",
		session: &TeamSession{Workspace: workspace}, sessionData: NewSession(), taskTracker: NewTaskTracker(),
	}
	c.SetWrapUp()
	c.SetWrapUp()

	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	wrapEvents := 0
	for _, event := range events {
		if event.Type == string(EventWrapUpPhase) {
			wrapEvents++
			if event.RunID != "run-wrap" || event.BranchID != "main" {
				t.Fatalf("wrap-up event binding = run:%q branch:%q", event.RunID, event.BranchID)
			}
		}
	}
	if wrapEvents != 1 {
		t.Fatalf("wrap_up_phase event count = %d, want 1", wrapEvents)
	}
	saved := LoadSession(workspace)
	if saved == nil || saved.PendingWrapUp == nil {
		t.Fatalf("pending wrap-up checkpoint = %#v", saved)
	}
	if pending := saved.PendingWrapUp; pending.RunID != "run-wrap" || pending.BranchID != "main" || !pending.EventDurable || pending.RequestedAt == "" {
		t.Fatalf("pending wrap-up binding = %#v", pending)
	}

	projected := ReduceToSessionData(events)
	if projected.PendingWrapUp == nil || !projected.PendingWrapUp.EventDurable {
		t.Fatalf("replayed wrap-up checkpoint = %#v", projected.PendingWrapUp)
	}
	if err := CompareCanonicalProjection(c.sessionData, events); err != nil {
		t.Fatalf("live wrap-up checkpoint differs from canonical event: %v", err)
	}
	projected = ReduceToSessionData(append(events, RunEvent{Type: string(EventRunStarted), RunID: "run-resume", BranchID: "main"}))
	if projected.PendingWrapUp != nil {
		t.Fatalf("new run did not supersede prior wrap-up checkpoint: %#v", projected.PendingWrapUp)
	}
}

func TestRunRoundResetPreservesEarlyWrapUpRequest(t *testing.T) {
	t.Parallel()
	c := &Coordinator{session: &TeamSession{}, sessionData: NewSession(), taskTracker: NewTaskTracker()}
	c.SetWrapUp()
	c.resetRoundStatePreservingWrapUp()
	if !c.IsWrapUp() {
		t.Fatal("round reset erased wrap-up requested before Run startup")
	}
}

func TestWrapUpEmergencyFinalizationCommitsCanonicalTerminalOutcome(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-wrap-terminal", "session-wrap-terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := &Coordinator{
		eventStore: store, executionRunID: "run-wrap-terminal", terminalLifecycleRunID: "run-wrap-terminal",
		session: &TeamSession{Workspace: workspace}, sessionData: NewSession(), taskTracker: NewTaskTracker(),
	}
	c.SetWrapUp()
	if err := c.EmergencyFinalizeRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	wrapEvents, finishedEvents := 0, 0
	for _, event := range events {
		switch event.Type {
		case string(EventWrapUpPhase):
			wrapEvents++
		case string(EventRunFinished):
			finishedEvents++
		}
	}
	if wrapEvents != 1 || finishedEvents != 1 {
		t.Fatalf("terminal event counts = wrap:%d finished:%d", wrapEvents, finishedEvents)
	}
	if c.sessionData.PendingWrapUp != nil || c.sessionData.RunResult == nil || c.sessionData.RunResult.RunID != "run-wrap-terminal" {
		t.Fatalf("terminal session projection = %#v", c.sessionData)
	}
}

func TestTerminalCommitClearsOnlyMatchingPendingWrapUp(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	c := &Coordinator{
		executionRunID: "run-wrap", terminalLifecycleRunID: "run-wrap",
		session: &TeamSession{Workspace: workspace}, sessionData: NewSession(),
	}
	c.sessionData.PendingWrapUp = &PendingWrapUp{RunID: "run-wrap", BranchID: "main", RequestedAt: time.Now().UTC().Format(time.RFC3339Nano), EventDurable: true}
	result := &RunResult{RunID: "run-wrap", Outcome: RunOutcomeCancelled}
	c.clearTerminalRecoveryAfterCommit(result, &PendingTerminalCommit{
		RunID: "run-wrap", BranchID: "main", IdempotencyKey: terminalFinishedIdempotencyKey("run-wrap"),
	})
	if c.sessionData.PendingWrapUp != nil {
		t.Fatalf("matching pending wrap-up was not cleared: %#v", c.sessionData.PendingWrapUp)
	}

	for _, pending := range []PendingWrapUp{
		{RunID: "older-run", BranchID: "main", EventDurable: true},
		{RunID: "run-wrap", BranchID: "another-branch", EventDurable: true},
	} {
		c.sessionData.PendingWrapUp = &pending
		c.clearTerminalRecoveryAfterCommit(result, &PendingTerminalCommit{
			RunID: "run-wrap", BranchID: "main", IdempotencyKey: terminalFinishedIdempotencyKey("run-wrap"),
		})
		if c.sessionData.PendingWrapUp != &pending {
			t.Fatalf("unrelated pending wrap-up was cleared: %+v", pending)
		}
	}
}

func TestPendingWrapUpProjectionRecoveryIsEventFirst(t *testing.T) {
	t.Parallel()
	pending := &PendingWrapUp{RunID: "run-wrap", BranchID: "main", RequestedAt: time.Now().UTC().Format(time.RFC3339Nano), EventDurable: true}
	if isProjectionPrefixOrRecoverable(&SessionData{PendingWrapUp: pending}, &SessionData{}, nil) {
		t.Fatal("checkpoint-only wrap-up marker was treated as safely deletable")
	}
	if !isProjectionPrefixOrRecoverable(&SessionData{}, &SessionData{PendingWrapUp: pending}, nil) {
		t.Fatal("durable wrap-up event was not allowed to repair a missing checkpoint")
	}
}

func TestEmergencyFinalizationCancelsActiveTaskBeforeTerminalSnapshot(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-emergency", "session-emergency")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tracker := NewTaskTracker()
	items := tracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "active work"}})
	if err := tracker.TodoList().TryUpdateStatusAndOutput(items[0].ID, TaskInProgress, "", ""); err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{
		eventStore: store, executionRunID: "run-emergency", terminalLifecycleRunID: "run-emergency",
		session: &TeamSession{Workspace: workspace}, sessionData: NewSession(), taskTracker: tracker,
	}
	if err := c.terminalizeEmergencyInterruptedTasks(); err != nil {
		t.Fatal(err)
	}
	if got := tracker.TodoList().Items()[0]; got.Status != TaskError || got.FailureEvent == nil || got.FailureEvent.FailureClass != FailureCancelled {
		t.Fatalf("emergency task outcome = %#v", got)
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	foundCancelled := false
	for _, event := range events {
		if event.Type == string(EventTaskCancelled) && event.TaskID == items[0].ID {
			foundCancelled = true
		}
	}
	if !foundCancelled {
		t.Fatalf("task_cancelled event missing: %#v", events)
	}
}

func TestActiveSetLastRunResultDoesNotElectOrPersistTerminalState(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	c := &Coordinator{
		executionRunID:         "run-projection-only",
		terminalLifecycleRunID: "run-projection-only",
		terminalLifecycleState: terminalLifecycleOpen,
		session:                &TeamSession{Workspace: workspace},
		sessionData:            NewSession(),
	}
	result := &RunResult{RunID: "run-projection-only", Outcome: RunOutcomePartial}
	c.SetLastRunResult(result)

	c.terminalLifecycleMu.Lock()
	state := c.terminalLifecycleState
	candidate := c.terminalLifecycleCandidate
	c.terminalLifecycleMu.Unlock()
	if state != terminalLifecycleOpen || candidate != nil {
		t.Fatalf("SetLastRunResult changed active terminal state: state=%d candidate=%#v", state, candidate)
	}
	if c.LastRunResult() != result {
		t.Fatal("projection API did not retain the in-memory result")
	}
	if c.sessionData.RunResult != nil {
		t.Fatal("unconfirmed active result was persisted to session data")
	}
}

func TestTerminalAppendFailureLeavesDownstreamProjectionsUnchanged(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-append-failure", "session-append-failure")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.closed = true
	c := &Coordinator{
		eventStore:             store,
		executionRunID:         "run-append-failure",
		terminalLifecycleRunID: "run-append-failure",
		terminalLifecycleState: terminalLifecycleOpen,
		session:                &TeamSession{Workspace: workspace},
		sessionData:            NewSession(),
		taskTracker:            NewTaskTracker(),
	}
	result := c.FinalizeRun(context.Background(), &RunResult{RunID: "run-append-failure", Outcome: RunOutcomeFailed}, nil)
	if result == nil || c.TerminalLifecycleConfirmed() {
		t.Fatalf("append failure was treated as confirmed: result=%#v confirmed=%v", result, c.TerminalLifecycleConfirmed())
	}
	if c.sessionData.RunResult != nil {
		t.Fatal("session result advanced after run_finished append failure")
	}
	if _, err := os.Stat(filepath.Join(workspace, statusDir)); !os.IsNotExist(err) {
		t.Fatalf("status projection advanced after append failure: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "runtime", "current-workset.json")); !os.IsNotExist(err) {
		t.Fatalf("workset projection advanced after append failure: err=%v", err)
	}
}

func TestTerminalSnapshotUsesOneRunAndEvidenceIdentity(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-identity", "session-identity")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := &Coordinator{
		eventStore:             store,
		executionRunID:         "run-identity",
		terminalLifecycleRunID: "run-identity",
		terminalLifecycleState: terminalLifecycleOpen,
		session:                &TeamSession{Workspace: workspace},
		sessionData:            NewSession(),
		taskTracker:            NewTaskTracker(),
	}
	result := c.FinalizeRun(context.Background(), &RunResult{RunID: "run-identity", Outcome: RunOutcomeFailed, Warnings: []string{"experience finalization timed out"}}, nil)
	if result == nil || !c.TerminalLifecycleConfirmed() || result.EvidenceManifest == nil {
		t.Fatalf("terminal snapshot incomplete: result=%#v confirmed=%v", result, c.TerminalLifecycleConfirmed())
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != "run_finished" {
			continue
		}
		var payload LifecycleEventPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.RunID != result.RunID || payload.EvidenceManifest == nil || payload.EvidenceManifest.ManifestHash != result.EvidenceManifest.ManifestHash {
			t.Fatalf("terminal identity mismatch: event=%#v result=%#v", payload, result)
		}
		if !slices.Equal(payload.Warnings, result.Warnings) {
			t.Fatalf("terminal warnings = %#v, want %#v", payload.Warnings, result.Warnings)
		}
		return
	}
	t.Fatal("run_finished event missing")
}

func TestTerminalCommitOutlivesExpiringWorkerContext(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-cancelled", "session-cancelled")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := &Coordinator{
		eventStore: store, executionRunID: "run-cancelled", terminalLifecycleRunID: "run-cancelled",
		terminalLifecycleState: terminalLifecycleOpen,
		session:                &TeamSession{Workspace: workspace},
		sessionData:            NewSession(),
		taskTracker:            NewTaskTracker(),
	}
	c.SetExperienceProcessor(delayedExperienceProcessor{delay: 25 * time.Millisecond})
	workerCtx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
	defer cancel()
	result := c.FinalizeRun(workerCtx, &RunResult{RunID: "run-cancelled", Outcome: RunOutcomeCancelled, StopReason: StopReasonCancelled, ExitCode: 130}, nil)
	if result == nil || !c.TerminalLifecycleConfirmed() {
		t.Fatalf("cancelled terminal result=%#v confirmed=%t recovery=%#v", result, c.TerminalLifecycleConfirmed(), c.sessionData.PendingTerminalCommit)
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	finished := 0
	for _, event := range events {
		if event.Type == string(EventRunFinished) {
			finished++
		}
	}
	if finished != 1 || c.sessionData.PendingTerminalCommit != nil || c.sessionData.RecoveryRequired {
		t.Fatalf("run_finished=%d session=%#v", finished, c.sessionData)
	}
}

func TestFinalizeRemainingTasksPreservesOperatorCancellationCause(t *testing.T) {
	t.Parallel()
	tracker := NewTaskTracker()
	items := tracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "active", Desc: "active task"},
		{Agent: "queued", Desc: "queued task"},
	})
	if err := tracker.TodoList().TryUpdateStatusAndOutput(items[0].ID, TaskInProgress, "running", ""); err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{session: &TeamSession{Workspace: t.TempDir()}, sessionData: NewSession(), taskTracker: tracker}
	c.wrapUp.Store(1)
	c.finalizeRemainingTasks(context.Canceled)
	got := tracker.TodoList().Items()
	if got[0].Status != TaskError || got[0].FailureEvent == nil || got[0].FailureEvent.FailureClass != FailureCancelled {
		t.Fatalf("active cancellation = %#v", got[0])
	}
	if got[1].Status != TaskSkipped || got[1].Detail != "skipped_due_to_operator_wrap_up" {
		t.Fatalf("queued cancellation = %#v", got[1])
	}
}

func TestFinalizeRunDoesNotSynthesizeNoProgressTerminalResult(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-no-progress", "session-no-progress")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := &Coordinator{eventStore: store, executionRunID: "run-no-progress", terminalLifecycleRunID: "run-no-progress"}
	if got := c.FinalizeRun(context.Background(), nil, nil); got != nil {
		t.Fatalf("nil finalization returned %#v", got)
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "run_finished" {
			t.Fatal("nil/no-progress finalization synthesized run_finished")
		}
	}
}

func TestRuntimeWorksetManifestRequiresExplicitRoleAndStableIdentity(t *testing.T) {
	t.Parallel()
	manifest := ArtifactRef{Path: "runtime/runs/r1/actions/a/workset/manifest.json"}
	falsePositive := ArtifactRef{Path: "workset.json", Kind: "output"}
	if isRuntimeWorksetManifest(falsePositive, manifest) {
		t.Fatal("path substring was accepted as a workset manifest")
	}
	declared := ArtifactRef{Kind: "workset_manifest", ID: "declared", SHA256: "sha"}
	produced := ArtifactRef{Kind: "workset_manifest", ID: "artifact", SHA256: "sha"}
	if !isRuntimeWorksetManifest(produced, declared) {
		t.Fatal("explicit workset_manifest kind was not accepted")
	}
	if produced.ID == "" || produced.SHA256 == "" {
		t.Fatal("workset manifest lacks stable identity")
	}
}

func TestLoadRuntimeWorksetProjectionRejectsWrongRunOrDigest(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	runID := "run-current"
	manifestPath := filepath.Join(workspace, "runtime", "runs", runID, "actions", "action-1", "workset", "manifest.json")
	manifest := []byte(`{"schema_version":1,"items":[{"key":"one"}]}`)
	if err := AtomicWriteFile(manifestPath, manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(manifest)
	pointer := RuntimeWorksetPointer{SchemaVersion: 1, RunID: runID, ActionInvocationID: "action-1", ManifestArtifactID: "artifact-1", ManifestSHA256: hex.EncodeToString(digest[:]), ManifestPath: "runtime/runs/run-current/actions/action-1/workset/manifest.json"}
	projection := RuntimeWorksetProjection{SchemaVersion: 1, RunID: runID, Pointers: []RuntimeWorksetPointer{pointer}}
	encoded, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteFile(filepath.Join(workspace, "runtime", "current-workset.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRuntimeWorksetProjection(workspace, runID); err != nil {
		t.Fatalf("valid projection rejected: %v", err)
	}
	if _, err := LoadRuntimeWorksetProjection(workspace, "run-other"); err == nil {
		t.Fatal("projection from another run was accepted")
	}
	if err := os.WriteFile(manifestPath, []byte(`{"schema_version":1,"items":[{"key":"changed"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRuntimeWorksetProjection(workspace, runID); err == nil {
		t.Fatal("digest-mismatched projection was accepted")
	}
}

func TestCompletedRunWithoutWorksetReplacesOlderWorkspaceProjection(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	currentPath := filepath.Join(workspace, "runtime", "current-workset.json")
	old := RuntimeWorksetProjection{SchemaVersion: 1, RunID: "run-20260907090000-old"}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteFile(currentPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	c := &Coordinator{session: &TeamSession{Workspace: workspace}}
	if err := c.clearStaleRuntimeWorksetProjection("run-20260907100000-new"); err != nil {
		t.Fatalf("clearStaleRuntimeWorksetProjection() error = %v", err)
	}
	var got RuntimeWorksetProjection
	data, err = os.ReadFile(currentPath)
	if err != nil {
		t.Fatalf("read replaced workspace projection: %v", err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode replaced workspace projection: %v", err)
	}
	if got.RunID != "run-20260907100000-new" || len(got.Pointers) != 0 {
		t.Fatalf("workspace projection = %#v, want empty projection for new run", got)
	}
}

func TestCompletedRunDoesNotRemoveNewerWorkspaceProjection(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	currentPath := filepath.Join(workspace, "runtime", "current-workset.json")
	newer := RuntimeWorksetProjection{SchemaVersion: 1, RunID: "run-20260907110000-newer"}
	data, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteFile(currentPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	c := &Coordinator{session: &TeamSession{Workspace: workspace}}
	if err := c.clearStaleRuntimeWorksetProjection("run-20260907100000-new"); err != nil {
		t.Fatalf("clearStaleRuntimeWorksetProjection() error = %v", err)
	}
	if _, err := os.Stat(currentPath); err != nil {
		t.Fatalf("newer workspace projection was removed: %v", err)
	}
}
