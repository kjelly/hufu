package inspect

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
)

func TestInspectReplayMatchesEligibleSessionProjection(t *testing.T) {
	fixture := buildRunFixture(t)
	saveCanonicalReplaySession(t, fixture)
	paths := []string{runtimestore.Path(fixture.workspace)}
	before := readExistingFiles(t, paths)
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID, SessionID: "session-inspect"})
	if err != nil {
		t.Fatal(err)
	}
	data := envelope.Data.(ReplayData)
	if data.OverallStatus != "match" {
		t.Fatalf("replay = %#v", data)
	}
	for _, name := range []string{"session.run", "session.tasks"} {
		check := findProjectionCheck(t, data.Checks, name)
		if check.Status != "match" {
			t.Fatalf("%s check = %#v", name, check)
		}
	}
	after := readExistingFiles(t, paths)
	for path, content := range before {
		if !bytes.Equal(content, after[path]) {
			t.Fatalf("replay changed %s", path)
		}
	}
}

func TestInspectReplayComparesMemoryAggregatesInMemory(t *testing.T) {
	workspace, observations := buildMemoryReplayFixture(t)
	repo, err := contextstore.OpenSQLite(filepath.Join(workspace, "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Append(t.Context(), contextstore.ContextItem{ID: "memory-1", Kind: contextstore.ContextPattern, Content: "safe", Scope: contextstore.Scope{ProjectID: "project-1"}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.RebuildExperienceAggregates(t.Context(), observations); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: workspace, RunID: "run-memory"})
	if err != nil {
		t.Fatal(err)
	}
	if check := findProjectionCheck(t, envelope.Data.(ReplayData).Checks, "memory_aggregates"); check.Status != "match" {
		t.Fatalf("memory check = %#v", check)
	}
}

// TestInspectReplayMatchesStrongEvidenceAtStoredPrecision replays real-shaped
// events: runtime timestamps carry nanoseconds, the projection stores
// milliseconds, and both evidence times must still match.
func TestInspectReplayMatchesStrongEvidenceAtStoredPrecision(t *testing.T) {
	retrieved := time.Date(2026, 2, 3, 4, 5, 6, 123456789, time.UTC)
	verified := retrieved.Add(90 * time.Second)
	workspace, observations := buildMemoryReplayFixture(t,
		team.RunEvent{
			Type: string(team.EventMemoryRetrieved), Actor: "runtime", TaskID: "task-memory", Attempt: 2,
			IdempotencyKey: "memory:retrieved:2", Timestamp: retrieved.Format(time.RFC3339Nano),
			Payload: jsonBytes(t, map[string]any{"context_item_id": "memory-1", "policy_version": "memory-policy-v1", "project_id": "project-1"}),
		},
		team.RunEvent{
			Type: "memory_outcome_recorded", Actor: "runtime", TaskID: "task-memory", Attempt: 2,
			IdempotencyKey: "memory:outcome:2", Timestamp: verified.Format(time.RFC3339Nano),
			Payload: jsonBytes(t, map[string]any{"context_item_id": "memory-1", "policy_version": "memory-policy-v1", "project_id": "project-1", "signal": "verification_passed", "direction": "positive", "effective_weight": 1, "causal_confidence": 1}),
		},
	)
	repo, err := contextstore.OpenSQLite(filepath.Join(workspace, "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Append(t.Context(), contextstore.ContextItem{ID: "memory-1", Kind: contextstore.ContextPattern, Content: "safe", Scope: contextstore.Scope{ProjectID: "project-1"}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.RebuildExperienceAggregates(t.Context(), observations); err != nil {
		t.Fatal(err)
	}
	aggregate, err := repo.ExperienceAggregate(t.Context(), "memory-1", "memory-policy-v1")
	if err != nil {
		t.Fatal(err)
	}
	if want := verified.Truncate(time.Millisecond); !aggregate.LastStrongEvidenceAt.Equal(want) || !aggregate.LastObservedAt.Equal(want) {
		t.Fatalf("aggregate times observed=%s strong=%s, want both %s", aggregate.LastObservedAt, aggregate.LastStrongEvidenceAt, want)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: workspace, RunID: "run-memory"})
	if err != nil {
		t.Fatal(err)
	}
	if check := findProjectionCheck(t, envelope.Data.(ReplayData).Checks, "memory_aggregates"); check.Status != "match" {
		t.Fatalf("memory check = %#v", check)
	}
}

func TestInspectReplayDetectsMemoryAggregateDrift(t *testing.T) {
	workspace, observations := buildMemoryReplayFixture(t)
	repo, err := contextstore.OpenSQLite(filepath.Join(workspace, "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Append(t.Context(), contextstore.ContextItem{ID: "memory-1", Kind: contextstore.ContextPattern, Content: "safe", Scope: contextstore.Scope{ProjectID: "project-1"}}); err != nil {
		t.Fatal(err)
	}
	drift := observations[0]
	drift.IdempotencyKey += ":projection-only"
	drift.ExposureDelta++
	if err := repo.RebuildExperienceAggregates(t.Context(), append(observations, drift)); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: workspace, RunID: "run-memory"})
	if err != nil {
		t.Fatal(err)
	}
	check := findProjectionCheck(t, envelope.Data.(ReplayData).Checks, "memory_aggregates")
	if check.Status != "drift" || len(check.DiffPaths) == 0 {
		t.Fatalf("memory drift check = %#v", check)
	}
	if envelope.Data.(ReplayData).OverallStatus != "drift" {
		t.Fatalf("replay status = %#v", envelope.Data)
	}
}

func buildMemoryReplayFixture(t *testing.T, extra ...team.RunEvent) (string, []contextstore.ExperienceObservation) {
	t.Helper()
	workspace := t.TempDir()
	store, err := team.NewEventStore(workspace, "run-memory", "session-memory")
	if err != nil {
		t.Fatal(err)
	}
	appendEvent := func(event team.RunEvent) {
		t.Helper()
		if _, err := store.AppendPersisted(event); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(team.RunEvent{Type: "run_started", Actor: "coordinator", Payload: jsonBytes(t, map[string]any{"goal": "memory replay"})})
	appendEvent(team.RunEvent{
		Type: string(team.EventMemoryRetrieved), Actor: "runtime", TaskID: "task-memory", Attempt: 1,
		IdempotencyKey: "memory:retrieved:1", Timestamp: time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC).Format(time.RFC3339Nano),
		Payload: jsonBytes(t, map[string]any{"context_item_id": "memory-1", "policy_version": "memory-policy-v1", "project_id": "project-1", "prior_alpha": 1, "prior_beta": 1, "utility_percentile": 0.1}),
	})
	for _, event := range extra {
		appendEvent(event)
	}
	appendEvent(team.RunEvent{Type: "run_finished", Actor: "coordinator", Payload: jsonBytes(t, team.RunResult{RunID: "run-memory", Outcome: team.RunOutcomePartial, StopReason: team.StopReasonUnresolvedTasks})})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	lineage, err := LoadLineage(t.Context(), InspectQuery{Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	events := make([]team.RunEvent, len(lineage.GlobalEvents))
	for index := range lineage.GlobalEvents {
		events[index] = lineage.GlobalEvents[index].Event
	}
	observations := team.ExperienceObservationsFromEvents(events, agent.DefaultMemoryLearningPolicy())
	return workspace, observations
}

func TestInspectReplayComparesTerminalLifecycleWithoutChangingTaskStatus(t *testing.T) {
	workspace := t.TempDir()
	store, err := team.NewEventStore(workspace, "run-terminal", "session-terminal")
	if err != nil {
		t.Fatal(err)
	}
	appendEvent := func(event team.RunEvent) {
		t.Helper()
		if _, err := store.AppendPersisted(event); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(team.RunEvent{Type: "run_started", Actor: "coordinator", Payload: jsonBytes(t, map[string]any{"goal": "terminal replay"})})
	terminal := team.TerminalSession{ID: "terminal-1", RunID: "run-terminal", OwnerTaskID: "task-terminal", ControllerTaskID: "task-terminal", Agent: "worker", State: team.TerminalSessionExited}
	appendEvent(team.RunEvent{Type: "terminal_session_exited", Actor: "terminal", TaskID: "task-terminal", Payload: jsonBytes(t, map[string]any{
		"session_id": terminal.ID, "run_id": terminal.RunID, "owner_task_id": terminal.OwnerTaskID, "controller_task_id": terminal.ControllerTaskID, "agent": terminal.Agent, "state": terminal.State, "output_refs": []team.ArtifactRef{},
	})})
	appendEvent(team.RunEvent{Type: "run_finished", Actor: "coordinator", Payload: jsonBytes(t, team.RunResult{RunID: "run-terminal", Outcome: team.RunOutcomePartial, StopReason: team.StopReasonUnresolvedTasks})})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	terminalJSON, err := json.Marshal([]team.TerminalSession{terminal})
	if err != nil {
		t.Fatal(err)
	}
	writeTerminalSessions(t, workspace, terminalJSON)
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: workspace, RunID: "run-terminal"})
	if err != nil {
		t.Fatal(err)
	}
	if check := findProjectionCheck(t, envelope.Data.(ReplayData).Checks, "terminal_sessions"); check.Status != "match" {
		t.Fatalf("terminal check = %#v", check)
	}
}

func TestInspectReplayReportsBoundedFieldPathsWithoutValues(t *testing.T) {
	fixture := buildRunFixture(t)
	saveCanonicalReplaySession(t, fixture)
	checkpoint, exists, err := team.LoadSessionReadOnly(fixture.workspace)
	if err != nil || !exists {
		t.Fatalf("load checkpoint: exists=%t err=%v", exists, err)
	}
	checkpoint.Tasks[0].Status = team.TaskError
	checkpoint.Tasks[0].Output = "private drift value"
	if err := team.SaveSession(fixture.workspace, checkpoint); err != nil {
		t.Fatal(err)
	}
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID, SessionID: "session-inspect"})
	if err != nil {
		t.Fatal(err)
	}
	data := envelope.Data.(ReplayData)
	if data.OverallStatus != "drift" || envelope.Integrity.Projection != "drift" {
		t.Fatalf("replay status = %#v integrity=%#v", data, envelope.Integrity)
	}
	taskCheck := findProjectionCheck(t, data.Checks, "session.tasks")
	if !slices.Contains(taskCheck.DiffPaths, "tasks[0].status") {
		t.Fatalf("task drift paths = %#v", taskCheck.DiffPaths)
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("private drift value")) {
		t.Fatalf("replay leaked values: %s", encoded)
	}
}

func TestInspectReplayRejectsHistoricalSessionProjectionComparison(t *testing.T) {
	fixture := buildRunFixture(t)
	saveCanonicalReplaySession(t, fixture)
	store, err := team.NewEventStore(fixture.workspace, "run-later", "session-later")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendPersisted(team.RunEvent{Type: "run_started", Actor: "coordinator", Payload: jsonBytes(t, map[string]any{"goal": "later"})}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID, SessionID: "session-inspect"})
	if err != nil {
		t.Fatal(err)
	}
	data := envelope.Data.(ReplayData)
	for _, name := range []string{"session.run", "session.tasks"} {
		check := findProjectionCheck(t, data.Checks, name)
		if check.Status != "unavailable" || check.ReasonCode != ReasonProjectionNotRunScoped {
			t.Fatalf("historical %s check = %#v", name, check)
		}
	}
}

func TestInspectReplayReportsUnavailableOptionalSessionProjection(t *testing.T) {
	fixture := buildRunFixture(t)
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"session.run", "session.tasks"} {
		check := findProjectionCheck(t, envelope.Data.(ReplayData).Checks, name)
		if check.Status != "unavailable" || check.ReasonCode != ReasonOptionalProjectionAbsent {
			t.Fatalf("optional %s check = %#v", name, check)
		}
	}
}

func TestInspectReplayReportsNonActiveSessionProjectionUnavailable(t *testing.T) {
	fixture := buildRunFixture(t)
	saveCanonicalReplaySession(t, fixture)
	lineage, err := LoadLineage(t.Context(), InspectQuery{Workspace: fixture.workspace})
	if err != nil {
		t.Fatal(err)
	}
	terminalID := lineage.Events[len(lineage.Events)-1].Event.ID
	tree := team.NewSessionTree()
	tree.Branches["feature"] = &team.SessionBranch{ID: "feature", Name: "feature", ParentID: "main", ForkEventID: terminalID}
	tree.ActiveBranch = "feature"
	if err := team.SaveSessionTree(fixture.workspace, tree); err != nil {
		t.Fatal(err)
	}
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID, BranchID: "main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"session.run", "session.tasks"} {
		check := findProjectionCheck(t, envelope.Data.(ReplayData).Checks, name)
		if check.Status != "unavailable" || check.ReasonCode != ReasonProjectionNotRunScoped {
			t.Fatalf("non-active %s check = %#v", name, check)
		}
	}
}

func TestInspectReplayReportsProjectionChangedDuringRead(t *testing.T) {
	fixture := buildRunFixture(t)
	saveCanonicalReplaySession(t, fixture)
	query := InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID}
	lineage, err := LoadLineage(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := selectRun(lineage, query)
	if err != nil {
		t.Fatal(err)
	}
	checks := replaySessionChecksWithReaders(query, lineage, selected, sessionProjectionReaders{
		loadSession: team.LoadSessionReadOnly,
		loadTree: func(string) (*team.SessionTree, error) {
			return &team.SessionTree{ActiveBranch: "changed"}, nil
		},
	})
	for _, check := range checks {
		if check.Status != "unavailable" || check.ReasonCode != ReasonProjectionChangedOnRead {
			t.Fatalf("changed projection check = %#v", check)
		}
	}
}

func TestInspectReplayRejectsBrokenGlobalHashChain(t *testing.T) {
	fixture := buildRunFixture(t)
	store, err := runtimestore.Open(t.Context(), fixture.workspace)
	if err != nil {
		t.Fatal(err)
	}
	// The payload is hashed; replacing the second event's payload breaks the
	// chain without touching any other row.
	result, err := store.DB().ExecContext(t.Context(), `UPDATE events SET payload = ? WHERE sequence = 2`, []byte(`{"tampered":true}`))
	if closeErr := store.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		t.Fatalf("tampered %d events (err %v), want 1", changed, err)
	}
	_, err = InspectReplay(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID})
	if !errors.Is(err, ErrIntegrity) {
		t.Fatalf("broken chain error = %v, want ErrIntegrity", err)
	}
}

func TestInspectReplayDoesNotInferTaskStatusFromTerminalProjection(t *testing.T) {
	fixture := buildRunFixture(t)
	saveCanonicalReplaySession(t, fixture)
	terminalJSON, err := json.Marshal([]team.TerminalSession{{
		ID: "orphan-terminal", RunID: fixture.runID, OwnerTaskID: fixture.taskID,
		State: team.TerminalSessionExited, Running: false,
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeTerminalSessions(t, fixture.workspace, terminalJSON)
	envelope, err := InspectReplay(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID})
	if err != nil {
		t.Fatal(err)
	}
	data := envelope.Data.(ReplayData)
	if findProjectionCheck(t, data.Checks, "terminal_sessions").Status != "drift" {
		t.Fatalf("terminal check = %#v", data.Checks)
	}
	if findProjectionCheck(t, data.Checks, "session.tasks").Status != "match" {
		t.Fatal("terminal process facts changed task projection result")
	}
}

func saveCanonicalReplaySession(t *testing.T, fixture runFixture) {
	t.Helper()
	lineage, err := LoadLineage(t.Context(), InspectQuery{Workspace: fixture.workspace})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := selectRun(lineage, InspectQuery{RunID: fixture.runID})
	if err != nil {
		t.Fatal(err)
	}
	canonical := team.ReduceToSessionData(selected.raw[:selected.terminalIndex+1])
	if err := team.SaveSession(fixture.workspace, canonical); err != nil {
		t.Fatal(err)
	}
}

// writeTerminalSessions writes the terminal session projection as the
// terminal_sessions runtime document.
func writeTerminalSessions(t *testing.T, workspace string, data []byte) {
	t.Helper()
	store, err := runtimestore.Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	err = store.PutDocument(t.Context(), runtimestore.DocumentTerminalSessions, data)
	if closeErr := store.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
}

func findProjectionCheck(t *testing.T, checks []ProjectionCheck, name string) ProjectionCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("projection check %q not found", name)
	return ProjectionCheck{}
}

func readExistingFiles(t *testing.T, paths []string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte, len(paths))
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[path] = content
	}
	return out
}

func TestReplayAttemptParityIncludesToolLoopDecision(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		mutate func(*team.ExecutionReceipt)
	}{
		{name: "matching"},
		{name: "changed stop", mutate: func(r *team.ExecutionReceipt) { r.WorkStopReason = "" }},
		{name: "changed outcome", mutate: func(r *team.ExecutionReceipt) { r.ToolLoop.Results[0].CallID = "different" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipt := team.ExecutionReceipt{Attempt: 1, WorkStopReason: "tool_loop",
				ToolLoop: &team.ToolLoopEvidence{TriggerCallID: "stop", Results: []team.ToolLoopResult{{CallID: "previous"}}}}
			other := receipt
			other.ToolLoop = receipt.ToolLoop.Clone()
			if tt.mutate != nil {
				tt.mutate(&other)
			}
			expected := []*team.TodoItem{{ID: "task", ExecutionReceipts: []team.ExecutionReceipt{receipt}}}
			actual := []*team.TodoItem{{ID: "task", ExecutionReceipts: []team.ExecutionReceipt{other}}}
			diffs := compareTaskProjections(expected, actual)
			if (tt.mutate == nil && len(diffs) != 0) || (tt.mutate != nil && !slices.Equal(diffs, []string{"tasks[0].execution_receipts"})) {
				t.Fatalf("unexpected differences: %v", diffs)
			}
		})
	}
}
