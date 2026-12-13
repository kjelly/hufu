package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/workspace"
)

const (
	historyTeam       = "review"
	historyRun        = "run-target"
	historyInvocation = "inv-target"
	historyBranch     = "target"
	historySession    = "session-target"
	historyTaskOutput = "saved task result"
	historyResponse   = "saved coordinator response"
)

type invocationHistoryFixture struct {
	binary, project, state, control, home string
}

func TestResumedInvocationInLargeHistoryCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("real CLI processes and persistent large-history fixture")
	}
	f := newInvocationHistoryFixture(t)
	store, err := team.NewEventStore(f.control, historyRun, historySession)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	tree := team.NewSessionTree()
	// Leave main checked out: workspace status must discover the inactive target.
	for _, name := range []string{"unrelated", historyBranch} {
		tree.Branches[name] = &team.SessionBranch{ID: name, Name: name}
	}
	if err := team.SaveSessionTree(f.control, tree); err != nil {
		t.Fatal(err)
	}
	const priorRuns = 2048
	var siblingEvent string
	for i := range priorRuns {
		branch := "main"
		if i%2 == 1 {
			branch = "unrelated"
		}
		event := team.RunEvent{BranchID: branch, SessionID: "session-" + branch, RunID: fmt.Sprintf("run-old-%d", i), InvocationID: fmt.Sprintf("inv-old-%d", i), Type: "run_started"}
		// A conflicting result for the same invocation must not leak from another branch.
		if i == priorRuns-1 {
			event.InvocationID = historyInvocation
		}
		appendInvocationHistory(t, store, event, map[string]any{"team": historyTeam})
		event.Type = "run_finished"
		siblingEvent = appendInvocationHistory(t, store, event, map[string]any{"outcome": "completed", "response": "unrelated historical response"}).ID
	}

	appendTarget := func(store *team.EventStore, kind, taskID string, payload any) team.RunEvent {
		t.Helper()
		return appendInvocationHistory(t, store, team.RunEvent{BranchID: historyBranch, InvocationID: historyInvocation, Type: kind, TaskID: taskID}, payload)
	}
	appendTarget(store, "run_started", "", map[string]any{"team": historyTeam})
	appendTarget(store, "task_created", "1", map[string]any{"id": "1", "status": "pending", "agent": "helper"})
	appendTarget(store, "task_started", "1", invocationHistoryTask("in_progress", 1))
	failed := appendTarget(store, "task_failed", "1", invocationHistoryTask("error", 0))
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Reconstruct the persisted continuation, not a live `hufu resume`: a new
	// writer records the second dispatch on the original run/session/branch.
	resumed, err := team.NewEventStore(f.control, historyRun, historySession)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resumed.Close() })
	appendTarget(resumed, "task_started", "1", invocationHistoryTask("in_progress", 2))
	completed := invocationHistoryTask("done", 0)
	completed["output"] = historyTaskOutput
	result := appendTarget(resumed, "task_completed", "1", completed)
	terminal := appendTarget(resumed, "run_finished", "", map[string]any{"outcome": "completed", "response": historyResponse})
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(runtimestore.Path(f.control))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture: runtime.sqlite=%d bytes, events=%d, runs=%d, branches=%d", info.Size(), priorRuns*2+7, priorRuns+1, len(tree.Branches))

	// Each public command starts a fresh process. Repeat the whole read set
	// without retaining a database connection or an in-memory projection.
	for _, pass := range []string{"initial", "reopened"} {
		t.Run(pass, func(t *testing.T) {
			f.assertProjections(t, failed, result, terminal, priorRuns*2+7)
		})
	}

	const budgetEvents = 257
	f.assertBudgetExhaustion(t, budgetEvents)
	f.assertSavedResults(t, failed, result, terminal, priorRuns*2+7+budgetEvents)

	// The exact-branch result must still verify the sibling's hash chain.
	db, err := runtimestore.Open(t.Context(), f.control)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Exec(t.Context(), "UPDATE events SET payload = '{}' WHERE id = ?", siblingEvent); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := f.run(t, f.resultsArgs("--branch", historyBranch)...)
	if err == nil || len(stdout) != 0 || !strings.Contains(string(stderr), "hash") {
		t.Fatalf("corrupt sibling: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}

func (f invocationHistoryFixture) assertBudgetExhaustion(t *testing.T, eventCount int) {
	t.Helper()
	store, err := team.NewEventStore(f.control, "run-old-0", "session-main")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// Exceed the production 256 MiB payload budget on main without adding
	// any content to the exact target lineage or changing the latest run.
	payload := resultsTestJSON(t, team.SessionMessageEventPayload{Role: "user", Content: strings.Repeat("history ", (1<<20)/8)})
	for range eventCount {
		if _, err := store.AppendPersisted(team.RunEvent{
			Type: "user_message_added", Actor: "user", BranchID: "main", InvocationID: "inv-old-0", Payload: payload,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(runtimestore.Path(f.control))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("over-budget fixture: runtime.sqlite=%d bytes, +%d events, same runs and branches", info.Size(), eventCount)
	stdout, stderr, err := f.run(t, f.resultsArgs("--all-branches", "--limit", "1")...)
	if err == nil || len(stdout) != 0 || !strings.Contains(string(stderr), "no partial results were returned") || !strings.Contains(string(stderr), "replace --all-branches with --branch") {
		t.Fatalf("budget exhaustion: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}

func newInvocationHistoryFixture(t *testing.T) invocationHistoryFixture {
	t.Helper()
	root := t.TempDir()
	f := invocationHistoryFixture{binary: buildTestBinary(t), project: filepath.Join(root, "project"), state: filepath.Join(root, "state"), home: root}
	if err := os.MkdirAll(filepath.Join(f.project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	manager, err := workspace.NewManager(f.state)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := manager.Resolve(t.Context(), workspace.ResolveRequest{StartDir: f.project, TeamName: historyTeam, Mode: workspace.ResolveEnsure})
	if err != nil {
		t.Fatal(err)
	}
	f.control = resolved.ControlRoot
	return f
}

func appendInvocationHistory(t *testing.T, store *team.EventStore, event team.RunEvent, payload any) team.RunEvent {
	t.Helper()
	event.Actor = "fixture"
	event.Timestamp = "2026-10-13T10:00:00Z"
	event.Payload = resultsTestJSON(t, payload)
	saved, err := store.AppendPersisted(event)
	if err != nil {
		t.Fatalf("append %s: %v", event.Type, err)
	}
	return saved
}

func invocationHistoryTask(status string, dispatch int) map[string]any {
	payload := map[string]any{"id": "1", "agent": "helper", "status": status, "attempt": 1, "recovery": "retry"}
	if dispatch > 0 {
		payload["dispatch_attempt"] = dispatch
	}
	if status == "error" {
		payload["failure_event"] = map[string]any{"task_id": "1", "failure_class": "execution", "retry_disposition": "none", "phase": "execution"}
	}
	return payload
}

func (f invocationHistoryFixture) run(t *testing.T, args ...string) ([]byte, []byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, f.binary, args...)
	command.Dir = f.project
	command.Env = []string{"HOME=" + f.home, "XDG_CONFIG_HOME=" + filepath.Join(f.home, "config"), "HUFU_STATE_HOME=" + f.state, "NO_COLOR=1", "TERM=dumb"}
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (f invocationHistoryFixture) resultsArgs(scope ...string) []string {
	return append([]string{"results", "invocation", historyInvocation, "--workspace", f.control, "--team", historyTeam, "--output", "json"}, scope...)
}

func (f invocationHistoryFixture) read(t *testing.T, dest any, args ...string) {
	t.Helper()
	stdout, stderr, err := f.run(t, args...)
	if err != nil {
		t.Fatalf("%v: %v\nstdout=%s\nstderr=%s", args, err, stdout, stderr)
	}
	if err := json.Unmarshal(stdout, dest); err != nil {
		t.Fatalf("%v: invalid JSON: %v\n%s", args, err, stdout)
	}
}

func readInvocationHistoryInspect[T any](t *testing.T, f invocationHistoryFixture, kind, id string, flags ...string) T {
	t.Helper()
	var view struct {
		Query     inspect.InspectQuery `json:"query"`
		Integrity inspect.Integrity    `json:"integrity"`
		Data      T                    `json:"data"`
	}
	args := []string{"inspect", kind, id, "--workspace", f.control, "--branch", historyBranch, "--output", "json"}
	f.read(t, &view, append(args, flags...)...)
	if view.Query.RunID != historyRun || view.Query.BranchID != historyBranch || view.Integrity.EventChain != "verified" {
		t.Fatalf("%s scope or integrity: %+v %+v", kind, view.Query, view.Integrity)
	}
	return view.Data
}

func (f invocationHistoryFixture) assertProjections(t *testing.T, failed, result, terminal team.RunEvent, eventCount int) {
	t.Helper()
	var response struct {
		Data workspaceStatusData `json:"data"`
	}
	f.read(t, &response, "workspace", "status", "--output", "json")
	status := response.Data
	latest := status.Latest
	if !status.Complete || latest == nil || latest.InvocationID != historyInvocation || latest.Team != historyTeam || latest.BranchID != historyBranch || latest.SessionID != historySession || latest.TaskStates["done"] != 1 {
		t.Fatalf("workspace status returned incomplete or unrelated run: %+v, teams=%+v", latest, status.Teams)

	}
	run := readInvocationHistoryInspect[inspect.RunData](t, f, "run", historyRun)
	wantAttempts := inspect.AttemptSummary{Lifecycle: inspect.LifecycleAttemptSummary{Total: 2, Failed: 1}}
	if run.RunID != historyRun || run.Outcome != "completed" || run.TerminalEventID != terminal.ID || run.AttemptSummary != wantAttempts || !reflect.DeepEqual(run, latest.Run) {
		t.Fatalf("inspect run disagrees with verified terminal history or workspace status: run=%+v status=%+v", run, latest.Run)
	}
	task := readInvocationHistoryInspect[inspect.TaskData](t, f, "task", "1", "--run", historyRun)
	if task.TaskID != "1" || task.Status != "done" || len(task.Attempts) != 0 || len(task.Dispatches) != 2 || task.Dispatches[0].Attempt != 1 || task.Dispatches[0].Status != "error" || task.Dispatches[1].Attempt != 2 || task.Dispatches[1].Status != "done" {
		t.Fatalf("unexpected task projection: %+v", task)
	}
	trace := readInvocationHistoryInspect[inspect.TraceData](t, f, "trace", historyRun)
	var lifecycle []string
	for _, entry := range trace.Entries {
		if entry.Ref.BranchID != historyBranch || entry.Ref.RunID != historyRun {
			t.Fatalf("out-of-scope trace entry: %+v", entry)
		}
		switch entry.Kind {
		case "task_started", "task_failed", "task_completed", "run_finished":
			lifecycle = append(lifecycle, entry.Kind)
		}
	}
	if !reflect.DeepEqual(lifecycle, []string{"task_started", "task_failed", "task_started", "task_completed", "run_finished"}) {
		t.Fatalf("unexpected trace history: %v", lifecycle)
	}
	f.assertSavedResults(t, failed, result, terminal, eventCount)
}

func (f invocationHistoryFixture) assertSavedResults(t *testing.T, failed, result, terminal team.RunEvent, eventCount int) {
	t.Helper()
	var results resultsEnvelope
	f.read(t, &results, f.resultsArgs("--branch", historyBranch)...)
	if results.Matched != 3 || len(results.Results) != 3 || results.NextCursor != "" || len(results.Coverage) != 1 || results.Coverage[0].Scope.Branch != historyBranch || results.Coverage[0].EventCount != eventCount || results.Coverage[0].MissingContent != 1 {
		t.Fatalf("incomplete or unscoped results: %+v", results)
	}
	type savedResult struct {
		kind, output, status, validity string
		attempt                        int
	}
	want := map[string]savedResult{
		failed.ID:   {"task", "", "error", "superseded", 1},
		result.ID:   {"task", historyTaskOutput, "done", "accepted", 1},
		terminal.ID: {"run_response", historyResponse, "completed", "accepted", 0},
	}
	for _, row := range results.Results {
		expected, ok := want[row.SourceEventID]
		if !ok || row.InvocationID != historyInvocation || row.RunID != historyRun || row.SessionID != historySession || row.SourceBranchID != historyBranch || (savedResult{row.Kind, row.Output, row.Status, row.Validity, row.Attempt}) != expected {
			t.Fatalf("unexpected saved result: %+v", row)
		}
		delete(want, row.SourceEventID)
	}
}
