package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/team"
)

// isolateSessionCLIGlobals clears the session command's package-level flag
// values and restores them afterwards. A flag an earlier test passed, such as
// fork's --new-task, otherwise stays set for commands run directly here.
func isolateSessionCLIGlobals(t *testing.T) {
	t.Helper()
	workspace, jsonOutput, forkName := sessionWorkspace, sessionJSON, sessionForkName
	metadataOnly, newTask := sessionMetadataOnly, sessionNewTask
	sessionWorkspace, sessionJSON, sessionForkName = "", false, ""
	sessionMetadataOnly, sessionNewTask = false, false
	t.Cleanup(func() {
		sessionWorkspace, sessionJSON, sessionForkName = workspace, jsonOutput, forkName
		sessionMetadataOnly, sessionNewTask = metadataOnly, newTask
	})
}

func TestCLISession_Subcommands(t *testing.T) {
	isolateSessionCLIGlobals(t)
	tempDir := t.TempDir()

	// Initialize session tree and event store in temp workspace
	st := team.NewSessionTree()
	b1, err := st.CreateBranch("test-feature", "", nil)
	if err != nil {
		t.Fatalf("CreateBranch failed: %v", err)
	}
	if err := team.SaveSessionTree(tempDir, st); err != nil {
		t.Fatalf("SaveSessionTree failed: %v", err)
	}

	es, err := team.NewEventStore(tempDir, "run-1", "session-1")
	if err != nil {
		t.Fatalf("NewEventStore failed: %v", err)
	}
	_ = es.Append(team.RunEvent{ID: "evt-1", BranchID: "main", Type: "run_started"})
	_ = es.Append(team.RunEvent{ID: "evt-2", BranchID: b1.ID, Type: "task_started"})
	_ = es.Close()

	root := newRootCommand()

	// 1. Test session list
	outBuf := new(bytes.Buffer)
	root.SetOut(outBuf)
	root.SetArgs([]string{"session", "list", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("session list failed: %v", err)
	}

	// 2. Test session tree
	root = newRootCommand()
	root.SetArgs([]string{"session", "tree", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("session tree failed: %v", err)
	}

	// 3. Test session label
	root = newRootCommand()
	root.SetArgs([]string{"session", "label", "main", "v1.0", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("session label failed: %v", err)
	}

	// 4. Test session fork
	root = newRootCommand()
	root.SetArgs([]string{"session", "fork", "main", "--name", "forked-via-cli", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("session fork failed: %v", err)
	}

	// 5. Test session checkout
	root = newRootCommand()
	root.SetArgs([]string{"session", "checkout", "forked-via-cli", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("session checkout failed: %v", err)
	}

	// 6. Test session diff
	root = newRootCommand()
	root.SetArgs([]string{"session", "diff", "main", "forked-via-cli", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("session diff failed: %v", err)
	}

	// Verify session tree saved correctly
	reloaded, err := team.LoadSessionTree(tempDir)
	if err != nil {
		t.Fatalf("LoadSessionTree failed: %v", err)
	}
	if reloaded.ActiveBranch != "forked-via-cli" {
		t.Errorf("expected active branch to be forked-via-cli, got %q", reloaded.ActiveBranch)
	}
	if reloaded.Labels["v1.0"] != "main" {
		t.Errorf("expected label v1.0 -> main, got %q", reloaded.Labels["v1.0"])
	}
}

func containsString(s, substr string) bool {
	return strings.Contains(s, substr) || filepath.Base(s) == substr
}

// TestCLISession_CheckoutRebuildsSession verifies that checkout rewrites
// the session checkpoint from the branch's event lineage so the next run
// resumes the checked-out branch's tasks.
func TestCLISession_CheckoutRebuildsSession(t *testing.T) {
	isolateSessionCLIGlobals(t)
	tempDir := t.TempDir()

	// Create main branch with 1 user message + 2 completed tasks via event store.
	es, err := team.NewEventStore(tempDir, "run-1", "session-1")
	if err != nil {
		t.Fatalf("NewEventStore failed: %v", err)
	}
	msgPayload, _ := json.Marshal(map[string]string{"role": "user", "content": "hello main"})
	_ = es.Append(team.RunEvent{ID: "evt-1", BranchID: "main", Type: "user_message_added", Payload: msgPayload})
	_ = es.Append(team.RunEvent{ID: "evt-2", BranchID: "main", Type: "task_completed", TaskID: "1", Payload: mustMarshal(map[string]string{"id": "1", "desc": "task one", "status": "done"})})
	_ = es.Append(team.RunEvent{ID: "evt-3", BranchID: "main", Type: "task_completed", TaskID: "2", Payload: mustMarshal(map[string]string{"id": "2", "desc": "task two", "status": "done"})})
	contextManifest := team.ContextInjectionManifest{SchemaVersion: 1, RequestID: "request-main-1", RequestHash: "request-hash", RunID: "run-1", TaskID: "1", Attempt: 1, Agent: "worker", Phase: team.PhaseExecute, Trigger: team.ContextTriggerTaskDispatch, Fingerprint: "manifest-main-1"}
	_ = es.Append(team.RunEvent{ID: "evt-context-1", BranchID: "main", Type: "task_context_manifest", TaskID: "1", Payload: mustMarshal(map[string]any{"id": "1", "context_manifests": []team.ContextInjectionManifest{contextManifest}})})
	_ = es.Close()

	// Save the session checkpoint to simulate a live main run with tasks 1+2.
	liveSession := &team.SessionData{}
	liveSession.AddEntry("user", "hello main")
	liveSession.Tasks = []*team.TodoItem{{ID: "1", Desc: "task one", Status: team.TaskDone}, {ID: "2", Desc: "task two", Status: team.TaskDone}}
	if err := team.SaveSession(tempDir, liveSession); err != nil {
		t.Fatalf("SaveSession failed: %v", err)
	}

	root := newRootCommand()

	// Fork exp via CLI (persists the branch to the session tree).
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"session", "fork", "main", "--name", "exp", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("fork exp failed: %v", err)
	}

	// Simulate an exp run: append an exp-only task to the event store and
	// save the session checkpoint with exp's tasks.
	es, _ = team.OpenEventStore(tempDir)
	if es != nil {
		_ = es.Append(team.RunEvent{ID: "evt-3", BranchID: "exp", Type: "task_completed", TaskID: "3", Payload: mustMarshal(map[string]string{"id": "3", "desc": "exp task three", "status": "done"})})
		_ = es.Close()
	}
	expSession := &team.SessionData{}
	expSession.AddEntry("user", "hello exp")
	expSession.Tasks = []*team.TodoItem{{ID: "3", Desc: "exp task three", Status: team.TaskDone}}
	// Branch state exp's checkpoint holds that main's lineage never had,
	// and workspace state every branch shares.
	expSession.PendingWrapUp = &team.PendingWrapUp{RunID: "run-exp", BranchID: "exp", RequestedAt: "2026-10-13T00:00:00Z"}
	expSession.RecoveryRequired, expSession.RecoveryReason = true, "exp needs recovery"
	expSession.WorkflowState = team.PhaseDone
	expSession.Rounds = 9
	if err := team.SaveSession(tempDir, expSession); err != nil {
		t.Fatalf("SaveSession failed: %v", err)
	}

	// Checkout main: the checkpoint must be rebuilt to main lineage (tasks 1+2 only).
	root = newRootCommand()
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"session", "checkout", "main", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("checkout main failed: %v", err)
	}

	sd := team.LoadSession(tempDir)
	if len(sd.Tasks) != 2 {
		t.Errorf("expected 2 tasks after checkout main, got %d: %+v", len(sd.Tasks), sd.Tasks)
	}
	if len(sd.Entries) != 1 || sd.Entries[0].Content != "hello main" {
		t.Errorf("expected main entries after checkout, got %+v", sd.Entries)
	}
	if len(sd.Tasks[0].ContextManifests) != 1 || sd.Tasks[0].ContextManifests[0].RequestID != contextManifest.RequestID || sd.Tasks[0].ContextManifests[0].Fingerprint != contextManifest.Fingerprint {
		t.Fatalf("checkout changed or lost context manifest identity: %#v", sd.Tasks[0].ContextManifests)
	}
	if sd.PendingWrapUp != nil || sd.RecoveryRequired || sd.WorkflowState != "" {
		t.Errorf("checkout kept exp's branch state: wrapUp=%+v recovery=%v workflow=%q", sd.PendingWrapUp, sd.RecoveryRequired, sd.WorkflowState)
	}
	if sd.Rounds != 9 {
		t.Errorf("checkout dropped workspace state: rounds=%d, want 9", sd.Rounds)
	}
}

func TestCLISession_CheckoutRefusesUnconfirmedTerminalCommit(t *testing.T) {
	tempDir := t.TempDir()
	es, err := team.NewEventStore(tempDir, "run-1", "session-1")
	if err != nil {
		t.Fatalf("NewEventStore failed: %v", err)
	}
	_ = es.Append(team.RunEvent{ID: "evt-1", BranchID: "main", Type: "user_message_added", Payload: mustMarshal(map[string]string{"role": "user", "content": "hello main"})})
	_ = es.Close()
	root := newRootCommand()
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"session", "fork", "main", "--name", "exp", "--workspace", tempDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("fork exp failed: %v", err)
	}
	live := &team.SessionData{}
	live.AddEntry("user", "hello exp")
	live.PendingTerminalCommit = &team.PendingTerminalCommit{RunID: "run-exp", BranchID: "exp", IdempotencyKey: "terminal:run-exp"}
	if err := team.SaveSession(tempDir, live); err != nil {
		t.Fatalf("SaveSession failed: %v", err)
	}

	root = newRootCommand()
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"session", "checkout", "main", "--workspace", tempDir})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "hufu resume") {
		t.Fatalf("checkout error = %v, want a refusal naming hufu resume", err)
	}
	tree, err := team.LoadSessionTree(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if active := tree.GetBranch(tree.ActiveBranch); active == nil || active.Name != "exp" {
		t.Fatalf("refused checkout switched the active branch to %+v", active)
	}
	if sd := team.LoadSession(tempDir); sd.PendingTerminalCommit == nil || len(sd.Entries) != 1 || sd.Entries[0].Content != "hello exp" {
		t.Fatalf("refused checkout changed the session checkpoint: %+v", sd)
	}
}

func mustMarshal(v any) []byte {
	data, _ := json.Marshal(v)
	return data
}
