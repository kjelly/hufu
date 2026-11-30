package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPendingTerminalCommitReconcilesDelayedAppendExactlyOnce(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-delayed", "session-delayed")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	c := &Coordinator{
		eventStore:             store,
		executionRunID:         "run-delayed",
		terminalLifecycleRunID: "run-delayed",
		terminalLifecycleState: terminalLifecycleOpen,
		session:                &TeamSession{Workspace: workspace},
		sessionData:            NewSession(),
		taskTracker:            NewTaskTracker(),
	}
	c.SetWrapUp()
	store.commitHook = func() error {
		// Cancel the caller only after the append has reached the fixture's
		// delayed acknowledgement. The hook retains the append until release.
		cancel()
		<-release
		return nil
	}
	candidate := &RunResult{RunID: "run-delayed", Outcome: RunOutcomeCancelled, StopReason: StopReasonCancelled}
	candidate, _ = c.electTerminalCandidate(candidate)
	c.prepareTerminalResult(candidate)
	c.finishTerminalPreparation()

	_, err = c.commitTerminalLifecycle(ctx, candidate)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "durability unknown") {
		t.Fatalf("commit error = %v, want bounded durability error", err)
	}
	saved := LoadSession(workspace)
	if saved == nil || !saved.RecoveryRequired || saved.PendingTerminalCommit == nil {
		t.Fatalf("pending recovery checkpoint = %#v", saved)
	}
	if saved.PendingTerminalCommit.RunID != "run-delayed" || saved.PendingTerminalCommit.IdempotencyKey != terminalFinishedIdempotencyKey("run-delayed") || saved.PendingTerminalCommit.BranchID != "main" {
		t.Fatalf("pending identity = %#v", saved.PendingTerminalCommit)
	}
	if saved.PendingWrapUp == nil || saved.PendingWrapUp.RunID != "run-delayed" || saved.PendingWrapUp.BranchID != "main" || !saved.PendingWrapUp.EventDurable {
		t.Fatalf("pending wrap-up = %#v", saved.PendingWrapUp)
	}

	unblock()
	if _, err := store.ReadEvents(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// The first restart may have recorded a missing event before the delayed
	// acknowledgement reached durable storage.
	saved.RecoveryReason = "pending terminal commit has no matching run_finished event"
	if err := SaveSession(workspace, saved); err != nil {
		t.Fatal(err)
	}
	readOnly, err := OpenEventStoreReadOnly(workspace)
	if err != nil {
		t.Fatal(err)
	}
	beforePreview, err := readOnly.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if err := readOnly.Close(); err != nil {
		t.Fatal(err)
	}
	preview := &ResumeSource{BranchID: "main", activeBranch: "main", workspace: workspace, lineage: beforePreview}
	if err := validateResumeCheckpointProjection(preview); err != nil {
		t.Fatalf("read-only preview refused the committed terminal result: %v", err)
	}
	if checkpoint := LoadSession(workspace); checkpoint.PendingTerminalCommit == nil || !checkpoint.RecoveryRequired || checkpoint.PendingWrapUp == nil {
		t.Fatalf("preview persisted terminal reconciliation: %#v", checkpoint)
	}

	restarted := &Coordinator{
		session:     &TeamSession{Workspace: workspace},
		sessionData: saved,
		taskTracker: NewTaskTracker(),
	}
	t.Cleanup(func() { _ = restarted.Close() })
	restarted.SetSessionData(saved)
	restarted.initEventStore()
	if restarted.sessionData.RecoveryRequired || restarted.sessionData.PendingTerminalCommit != nil || restarted.sessionData.PendingWrapUp != nil {
		t.Fatalf("terminal reconciliation left recovery state: reason=%q terminal=%+v wrap-up=%+v", restarted.sessionData.RecoveryReason, restarted.sessionData.PendingTerminalCommit, restarted.sessionData.PendingWrapUp)
	}
	if restarted.sessionData.RunResult == nil || restarted.sessionData.RunResult.RunID != "run-delayed" {
		t.Fatalf("reconciled run result = %#v", restarted.sessionData.RunResult)
	}
	if err := restarted.checkRunAdmission(); err != nil {
		t.Fatalf("reconciled session remained inadmissible: %v", err)
	}
	events, err := restarted.eventStore.ReadEvents()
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
	if err := CompareCanonicalProjection(LoadSession(workspace), events); err != nil {
		t.Fatalf("restarted checkpoint differs from replay: %v", err)
	}
}

func TestPendingTerminalEventRejectsConflictingAndSupersededHistory(t *testing.T) {
	t.Parallel()
	pending := &PendingTerminalCommit{RunID: "run-previous", BranchID: "main", IdempotencyKey: terminalFinishedIdempotencyKey("run-previous")}
	terminal := RunEvent{Type: "run_finished", RunID: pending.RunID, BranchID: pending.BranchID,
		IdempotencyKey: pending.IdempotencyKey, Payload: []byte(`{"outcome":"partial","stop_reason":"budget_exceeded"}`)}
	conflicting := terminal
	conflicting.IdempotencyKey = "run_finished:conflict"
	malformed := terminal
	malformed.Payload = []byte(`{}`)
	for _, test := range []struct {
		name    string
		lineage []RunEvent
	}{
		{name: "earlier conflicting terminal", lineage: []RunEvent{conflicting, terminal}},
		{name: "duplicate terminal", lineage: []RunEvent{terminal, terminal}},
		{name: "malformed terminal", lineage: []RunEvent{malformed}},
		{name: "new workflow cycle", lineage: []RunEvent{terminal, {Type: string(EventWorkflowCycleStarted), RunID: "run-new", BranchID: "main"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := findPendingTerminalEvent(test.lineage, pending, "main"); err == nil {
				t.Fatal("unproven terminal admitted")
			}
		})
	}
}

func TestEmergencyWaiterTimeoutDoesNotLeaveRecoveryAfterNormalCommit(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-emergency-waiter", "session-emergency-waiter")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	store.commitHook = func() error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return nil
	}
	c := &Coordinator{
		eventStore:             store,
		executionRunID:         "run-emergency-waiter",
		terminalLifecycleRunID: "run-emergency-waiter",
		terminalLifecycleState: terminalLifecycleOpen,
		session:                &TeamSession{Workspace: workspace},
		sessionData:            NewSession(),
		taskTracker:            NewTaskTracker(),
	}
	candidate := &RunResult{RunID: "run-emergency-waiter", Outcome: RunOutcomeFailed}
	candidate, elected := c.electTerminalCandidate(candidate)
	if !elected {
		t.Fatal("normal finalizer did not elect the terminal candidate")
	}
	c.prepareTerminalResult(candidate)
	c.finishTerminalPreparation()

	normalDone := make(chan error, 1)
	go func() {
		_, normalErr := c.commitTerminalLifecycle(context.Background(), candidate)
		normalDone <- normalErr
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("normal append did not reach delayed sync")
	}

	emergencyCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	emergencyErr := c.EmergencyFinalizeRun(emergencyCtx)
	cancel()
	if emergencyErr == nil || !strings.Contains(emergencyErr.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("emergency waiter error = %v, want context deadline", emergencyErr)
	}
	saved := LoadSession(workspace)
	if saved == nil || !saved.RecoveryRequired || saved.PendingTerminalCommit == nil {
		t.Fatalf("emergency timeout checkpoint = %#v", saved)
	}

	close(release)
	select {
	case normalErr := <-normalDone:
		if normalErr != nil {
			t.Fatalf("normal canonical commit failed: %v", normalErr)
		}
	case <-time.After(time.Second):
		t.Fatal("normal canonical commit did not complete after release")
	}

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
	saved = LoadSession(workspace)
	if saved == nil || saved.RecoveryRequired || saved.PendingTerminalCommit != nil {
		t.Fatalf("post-commit recovery state = %#v", saved)
	}
	if err := c.checkRunAdmission(); err != nil {
		t.Fatalf("next admission remained blocked: %v", err)
	}
}

func TestPendingTerminalCommitWrongIdentityRemainsRecoveryRequired(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		eventKey    string
		eventBranch string
		barrier     string
	}{
		{name: "wrong key", eventKey: "run_finished:other", eventBranch: "main"},
		{name: "wrong branch", eventKey: terminalFinishedIdempotencyKey("run-invalid"), eventBranch: "feature"},
		{name: "unrelated recovery", eventKey: terminalFinishedIdempotencyKey("run-invalid"), eventBranch: "main", barrier: "cost ledger replay failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			store, err := NewEventStore(workspace, "run-invalid", "session-invalid")
			if err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(map[string]any{"run_id": "run-invalid", "outcome": RunOutcomeFailed})
			if _, err := store.AppendPersisted(RunEvent{
				Type: "run_finished", RunID: "run-invalid", BranchID: test.eventBranch,
				Actor: "coordinator", IdempotencyKey: test.eventKey, Payload: payload,
			}); err != nil {
				t.Fatal(err)
			}
			_ = store.Close()
			session := NewSession()
			session.RecoveryRequired = true
			session.RecoveryReason = "terminal persistence failure: event durability unknown"
			if test.barrier != "" {
				session.RecoveryReason = test.barrier
			}
			session.PendingTerminalCommit = &PendingTerminalCommit{RunID: "run-invalid", IdempotencyKey: terminalFinishedIdempotencyKey("run-invalid"), BranchID: "main"}
			if err := SaveSession(workspace, session); err != nil {
				t.Fatal(err)
			}
			restarted := &Coordinator{session: &TeamSession{Workspace: workspace}, sessionData: LoadSession(workspace), taskTracker: NewTaskTracker()}
			restarted.SetSessionData(restarted.sessionData)
			restarted.initEventStore()
			if !restarted.sessionData.RecoveryRequired || restarted.sessionData.PendingTerminalCommit == nil {
				t.Fatalf("invalid pending identity was cleared: %#v", restarted.sessionData)
			}
			if err := restarted.checkRunAdmission(); err == nil {
				t.Fatal("invalid pending identity was admitted")
			}
			if test.barrier != "" && restarted.sessionData.RecoveryReason != test.barrier {
				t.Fatalf("pending terminal changed unrelated recovery reason: %s", restarted.sessionData.RecoveryReason)
			}
		})
	}
}

func TestRuntimeWorksetPointerRequiresCanonicalEvidenceMembership(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	content := []byte(`{"schema_version":1,"items":[]}`)
	digest := sha256.Sum256(content)
	sha := hex.EncodeToString(digest[:])
	path := filepath.Join(workspace, "runtime", "runs", "run-workset", "actions", "action-1", "workset", "manifest.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	ref := ArtifactRef{ID: "manifest-member", SHA256: sha}
	manifest := &EvidenceManifest{RunID: "run-workset", Status: "accepted", ArtifactRefs: []ArtifactRef{ref}}
	if err := manifest.Seal(); err != nil {
		t.Fatal(err)
	}
	result := &RunResult{RunID: "run-workset", EvidenceManifest: manifest}
	projection := RuntimeWorksetProjection{RunID: "run-workset", Pointers: []RuntimeWorksetPointer{{
		RunID: "run-workset", ManifestArtifactID: "outsider", ManifestSHA256: sha,
		ManifestPath: "runtime/runs/run-workset/actions/action-1/workset/manifest.json",
	}}}
	data, _ := json.Marshal(projection)
	if err := os.MkdirAll(filepath.Join(workspace, "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "runtime", "current-workset.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRuntimeWorksetProjection(workspace, result); err == nil || !strings.Contains(err.Error(), "outside canonical evidence manifest") {
		t.Fatalf("outsider pointer error = %v", err)
	}

	projection.Pointers[0].ManifestArtifactID = ref.ID
	data, _ = json.Marshal(projection)
	if err := os.WriteFile(filepath.Join(workspace, "runtime", "current-workset.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRuntimeWorksetProjection(workspace, result); err != nil {
		t.Fatalf("exact evidence member rejected: %v", err)
	}
}

func TestCanonicalRunSnapshotUsesActiveBranchLineage(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	tree := NewSessionTree()
	feature, err := tree.CreateRootBranch("feature")
	if err != nil {
		t.Fatal(err)
	}
	tree.ActiveBranch = feature.ID
	if err := SaveSessionTree(workspace, tree); err != nil {
		t.Fatal(err)
	}
	store, err := NewEventStore(workspace, "run-main", "session-branch")
	if err != nil {
		t.Fatal(err)
	}
	mainPayload, _ := json.Marshal(map[string]any{"run_id": "run-main", "outcome": RunOutcomeFailed})
	if _, err := store.AppendPersisted(RunEvent{Type: "run_finished", RunID: "run-main", BranchID: "main", Actor: "coordinator", Payload: mainPayload}); err != nil {
		t.Fatal(err)
	}
	featurePayload, _ := json.Marshal(map[string]any{"run_id": "run-feature", "outcome": RunOutcomePartial})
	if _, err := store.AppendPersisted(RunEvent{Type: "run_finished", RunID: "run-feature", BranchID: feature.ID, Actor: "coordinator", Payload: featurePayload}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := LoadCanonicalRunFinishedSnapshot(workspace, "")
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.RunID != "run-feature" {
		t.Fatalf("canonical branch result = %#v, want feature run", result)
	}
}

func TestCanonicalRunSnapshotUsesEnvelopeRunIDForHistoricalPayload(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store, err := NewEventStore(workspace, "run-historical", "session-historical")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"outcome": RunOutcomeFailed})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendPersisted(RunEvent{
		Type: "run_finished", RunID: "run-historical", BranchID: "main", Actor: "coordinator", Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	result, err := LoadCanonicalRunFinishedSnapshot(workspace, "run-historical")
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.RunID != "run-historical" {
		t.Fatalf("canonical historical result = %#v, want envelope run ID", result)
	}
}
