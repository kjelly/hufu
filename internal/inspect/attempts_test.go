package inspect

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/team"
)

// nativeActionRetryFixture replays what the action runtime records when a
// native action's provider fails, is retried and ends blocked: two dispatch
// attempts in lifecycle events and no execution receipt, because a receipt is
// only written for a successful action. Payloads are trimmed to the fields
// the projections read; internal/team pins the runtime side of this shape.
func nativeActionRetryFixture(t *testing.T) runFixture {
	t.Helper()
	fixture := runFixture{workspace: t.TempDir(), runID: "run-native-action", taskID: "1"}
	store, err := team.NewEventStore(fixture.workspace, fixture.runID, "session-native-action")
	if err != nil {
		t.Fatal(err)
	}
	appendEvent := func(kind, taskID string, payload any) {
		t.Helper()
		if _, err := store.AppendPersisted(team.RunEvent{Type: kind, Actor: "coordinator", TaskID: taskID, Payload: jsonBytes(t, payload)}); err != nil {
			t.Fatal(err)
		}
	}
	task := func(status team.TaskStatus, extra map[string]any) map[string]any {
		payload := map[string]any{"id": fixture.taskID, "agent": "runtime-engineer", "status": status, "attempt": 1, "occurrence_revision": 1, "recovery": "retry"}
		for key, value := range extra {
			payload[key] = value
		}
		return payload
	}
	action := func(sequence, status string) map[string]any {
		return map[string]any{"action_id": "structured-action-1-" + sequence, "action_status": status, "agent": "runtime-engineer", "capability": "diagnostics", "tool_name": "prepare"}
	}
	failure := map[string]any{"task_id": fixture.taskID, "failure_class": "execution", "retry_disposition": "none", "phase": "execution"}

	appendEvent("run_started", "", map[string]any{"goal": "prepare"})
	appendEvent("task_created", fixture.taskID, task(team.TaskPending, nil))
	appendEvent("action_started", fixture.taskID, action("1", "started"))
	appendEvent("task_started", fixture.taskID, task(team.TaskInProgress, map[string]any{"dispatch_attempt": 1}))
	// A same-status re-commit carries no dispatch_attempt and starts nothing.
	appendEvent("task_started", fixture.taskID, task(team.TaskInProgress, nil))
	appendEvent("task_failed", fixture.taskID, task(team.TaskError, map[string]any{"failure_event": failure}))
	appendEvent("action_failed", fixture.taskID, action("1", "failure"))
	appendEvent("action_started", fixture.taskID, action("2", "started"))
	appendEvent("task_started", fixture.taskID, task(team.TaskInProgress, map[string]any{"dispatch_attempt": 2, "failure_event": failure}))
	appendEvent("task_blocked", fixture.taskID, task(team.TaskBlocked, map[string]any{"failure_event": failure}))
	appendEvent("action_failed", fixture.taskID, action("2", "failure"))
	appendEvent("run_finished", "", team.RunResult{
		RunID: fixture.runID, Outcome: team.RunOutcomeBlocked, StopReason: team.StopReasonUnresolvedTasks,
		Stats: team.RunStats{TasksTotal: 1, TasksUnresolved: 1},
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// TestReceiptlessNativeActionAttemptsAgreeAcrossProjections is the issue #123
// reproduction: run and task used to report zero attempts while the worker

// TestReceiptlessNativeActionDispatchesAgreeAcrossProjections is the issue
// #123 reproduction: run and task used to report no attempt while the worker
// hub and trace reported the two dispatches that ran. Receipts and dispatches
// are reported side by side; the dispatches come from the worker hub's own
// projection, so they agree with it by construction.
func TestReceiptlessNativeActionDispatchesAgreeAcrossProjections(t *testing.T) {
	fixture := nativeActionRetryFixture(t)
	saveCanonicalReplaySession(t, fixture)
	query := InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID, SessionID: "session-native-action"}

	wantSummary := AttemptSummary{Lifecycle: LifecycleAttemptSummary{Total: 2, Failed: 2}}
	wantDispatches := []DispatchData{
		{Attempt: 1, OccurrenceAttempt: 1, Status: "error", FailureClass: "execution"},
		{Attempt: 2, OccurrenceAttempt: 1, Status: "blocked", FailureClass: "execution"},
	}
	runSummary := func() AttemptSummary {
		t.Helper()
		envelope, err := InspectRun(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		return envelope.Data.(RunData).AttemptSummary
	}
	if got := runSummary(); got != wantSummary {
		t.Fatalf("run attempt summary = %+v, want %+v", got, wantSummary)
	}

	hub, err := LoadWorkerAttempts(t.Context(), fixture.workspace, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if hub.Summary.Attempts != wantSummary.Lifecycle.Total {
		t.Fatalf("worker hub attempts = %d, want %d", hub.Summary.Attempts, wantSummary.Lifecycle.Total)
	}

	traceEnvelope, err := InspectTrace(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, entry := range traceEnvelope.Data.(TraceData).Entries {
		kinds[entry.Kind]++
	}
	if kinds["action_started"] != 2 || kinds["action_failed"] != 2 || kinds["task_failed"] != 1 || kinds["task_blocked"] != 1 {
		t.Fatalf("trace kinds = %v, want two failed action executions ending failed then blocked", kinds)
	}

	replayEnvelope, err := InspectReplay(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	replay := replayEnvelope.Data.(ReplayData)
	for _, name := range []string{"session.run", "session.tasks"} {
		if check := findProjectionCheck(t, replay.Checks, name); check.Status != "match" {
			t.Fatalf("%s check = %+v", name, check)
		}
	}
	if got := runSummary(); got != wantSummary {
		t.Fatalf("run attempt summary after replay = %+v, want %+v", got, wantSummary)
	}

	tests := []struct {
		name    string
		attempt int
		want    []DispatchData
		wantErr error
	}{
		{name: "all dispatches", want: wantDispatches},
		{name: "failed dispatch", attempt: 1, want: wantDispatches[:1]},
		{name: "blocked retry", attempt: 2, want: wantDispatches[1:]},
		{name: "dispatch that never started", attempt: 3, wantErr: ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			taskQuery := query
			taskQuery.TaskID, taskQuery.Attempt = fixture.taskID, tt.attempt
			envelope, err := InspectTask(t.Context(), taskQuery)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				return
			}
			data := envelope.Data.(TaskData)
			if len(data.Attempts) != 0 || !reflect.DeepEqual(data.Dispatches, tt.want) {
				t.Fatalf("attempts = %+v dispatches = %+v, want no attempts and %+v", data.Attempts, data.Dispatches, tt.want)
			}
		})
	}
}

// TestAttemptSummaryKeepsReceiptCountsBesideDispatches pins that receipt
// counts keep their meaning: a receipt-backed run without lifecycle events
// counts its receipt and no dispatch.
func TestAttemptSummaryKeepsReceiptCountsBesideDispatches(t *testing.T) {
	tests := []struct {
		name    string
		fixture func(*testing.T) runFixture
		want    AttemptSummary
	}{
		{name: "receipt only", fixture: func(t *testing.T) runFixture { return buildRunFixture(t) }, want: AttemptSummary{Total: 1}},
		{name: "dispatches only", fixture: nativeActionRetryFixture, want: AttemptSummary{Lifecycle: LifecycleAttemptSummary{Total: 2, Failed: 2}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := tt.fixture(t)
			envelope, err := InspectRun(t.Context(), InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID})
			if err != nil {
				t.Fatal(err)
			}
			if got := envelope.Data.(RunData).AttemptSummary; got != tt.want {
				t.Fatalf("attempt summary = %+v, want %+v", got, tt.want)
			}
		})
	}
}
