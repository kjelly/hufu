package inspect

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/auditverify"
	"github.com/kjelly/hufu/internal/execution"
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
// hub and trace reported the two that ran.
func TestReceiptlessNativeActionAttemptsAgreeAcrossProjections(t *testing.T) {
	fixture := nativeActionRetryFixture(t)
	saveCanonicalReplaySession(t, fixture)
	query := InspectQuery{Workspace: fixture.workspace, RunID: fixture.runID, SessionID: "session-native-action"}

	wantSummary := AttemptSummary{Total: 2, Failed: 2, WithoutReceipt: 2}
	wantAttempts := []AttemptData{
		{Attempt: 1, Receipt: AttemptReceiptUnavailable, Status: "error", FailureClass: "execution", VerificationStatus: "unavailable"},
		{Attempt: 2, Receipt: AttemptReceiptUnavailable, Status: "blocked", FailureClass: "execution", VerificationStatus: "unavailable"},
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

	taskQuery := query
	taskQuery.TaskID = fixture.taskID
	taskEnvelope, err := InspectTask(t.Context(), taskQuery)
	if err != nil {
		t.Fatal(err)
	}
	taskData := taskEnvelope.Data.(TaskData)
	if !reflect.DeepEqual(taskData.Attempts, wantAttempts) {
		t.Fatalf("task attempts = %+v, want %+v", taskData.Attempts, wantAttempts)
	}
	if taskData.Status != "blocked" {
		t.Fatalf("task status = %q, want blocked", taskData.Status)
	}

	hub, err := LoadWorkerAttempts(t.Context(), fixture.workspace, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if hub.Summary.Attempts != wantSummary.Total || len(hub.Attempts) != len(wantAttempts) {
		t.Fatalf("worker hub = %+v, want %d attempts", hub, wantSummary.Total)
	}
	for index, view := range hub.Attempts {
		want := wantAttempts[index]
		if view.Attempt != want.Attempt || view.TaskStatus != want.Status || view.FailureClass != want.FailureClass || view.Activity != WorkerActivityTerminal {
			t.Fatalf("worker attempt %d = %+v, want %+v", index, view, want)
		}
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
	// The persisted session projection does not feed the attempt summary.
	if got := runSummary(); got != wantSummary {
		t.Fatalf("run attempt summary after replay = %+v, want %+v", got, wantSummary)
	}

	tests := []struct {
		name    string
		attempt int
		want    []AttemptData
		wantErr error
	}{
		{name: "failed attempt", attempt: 1, want: wantAttempts[:1]},
		{name: "blocked retry", attempt: 2, want: wantAttempts[1:]},
		{name: "attempt that never started", attempt: 3, wantErr: ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attemptQuery := taskQuery
			attemptQuery.Attempt = tt.attempt
			envelope, err := InspectTask(t.Context(), attemptQuery)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				return
			}
			if got := envelope.Data.(TaskData).Attempts; !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("attempts = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSummarizeAttemptsCountsReceiptsAndReceiptlessLifecycleAttempts(t *testing.T) {
	const runID = "run-1"
	exit := func(code int) *int { return &code }
	receipt := func(run string, attempt, occurrence int, code *int) team.ExecutionReceipt {
		return team.ExecutionReceipt{RunID: run, TaskID: "1", Attempt: attempt, OccurrenceAttempt: occurrence, ExitCode: code}
	}
	view := func(run string, attempt, occurrence int, status team.TaskStatus) lifecycleAttempt {
		return lifecycleAttempt{view: WorkerAttemptView{InvocationRunID: run, TaskID: "1", Attempt: attempt, OccurrenceAttempt: occurrence, TaskStatus: string(status)}}
	}
	tests := []struct {
		name     string
		receipts []team.ExecutionReceipt
		views    []lifecycleAttempt
		want     AttemptSummary
	}{
		{name: "no evidence"},
		{
			name:     "receipts without lifecycle events keep their count",
			receipts: []team.ExecutionReceipt{receipt(runID, 1, 0, exit(1)), receipt(runID, 2, 0, exit(0))},
			want:     AttemptSummary{Total: 2, Failed: 1},
		},
		{
			name:     "a receipt and its lifecycle attempt are one attempt",
			receipts: []team.ExecutionReceipt{receipt(runID, 1, 1, exit(1))},
			views:    []lifecycleAttempt{view(runID, 1, 1, team.TaskError)},
			want:     AttemptSummary{Total: 1, Failed: 1},
		},
		{
			name:     "a receiptless retry adds to a receipt-backed attempt",
			receipts: []team.ExecutionReceipt{receipt(runID, 1, 1, exit(0))},
			views:    []lifecycleAttempt{view(runID, 1, 1, team.TaskInProgress), view(runID, 2, 1, team.TaskBlocked)},
			want:     AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 1},
		},
		{
			name:  "a running attempt is counted but not failed",
			views: []lifecycleAttempt{view(runID, 1, 1, team.TaskInProgress)},
			want:  AttemptSummary{Total: 1, WithoutReceipt: 1},
		},
		{
			name:     "a later occurrence is not covered by an earlier occurrence's receipt",
			receipts: []team.ExecutionReceipt{receipt(runID, 1, 1, exit(0))},
			views:    []lifecycleAttempt{view(runID, 1, 1, team.TaskDone), view(runID, 1, 2, team.TaskError)},
			want:     AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 1},
		},
		{
			name:     "a receipt covers only the latest attempt that reused its dispatch number",
			receipts: []team.ExecutionReceipt{receipt(runID, 1, 1, exit(0))},
			views:    []lifecycleAttempt{view(runID, 1, 1, team.TaskError), view(runID, 1, 1, team.TaskDone)},
			want:     AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 1},
		},
		{
			name:     "two receipts cover two attempts with the same dispatch number",
			receipts: []team.ExecutionReceipt{receipt(runID, 1, 1, exit(1)), receipt(runID, 1, 1, exit(0))},
			views:    []lifecycleAttempt{view(runID, 1, 1, team.TaskError), view(runID, 1, 1, team.TaskDone)},
			want:     AttemptSummary{Total: 2, Failed: 1},
		},
		{
			name:     "a receipt without an occurrence covers one attempt, not every occurrence",
			receipts: []team.ExecutionReceipt{receipt(runID, 1, 0, exit(0))},
			views:    []lifecycleAttempt{view(runID, 1, 1, team.TaskError), view(runID, 1, 2, team.TaskDone)},
			want:     AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 1},
		},
		{
			name:     "other runs are excluded",
			receipts: []team.ExecutionReceipt{receipt("run-0", 1, 1, exit(1))},
			views:    []lifecycleAttempt{view("run-0", 2, 1, team.TaskError)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tasks := []*team.TodoItem{nil, {ID: "1", ExecutionReceipts: tt.receipts}}
			if got := summarizeAttempts(tasks, runID, tt.views); got != tt.want {
				t.Fatalf("summary = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestRunLifecycleAttemptsKeepOneOutcomePerDispatch covers dispatches whose
// events alone decide the count and outcome, before any receipt exists.
func TestRunLifecycleAttemptsKeepOneOutcomePerDispatch(t *testing.T) {
	const runID = "run-1"
	lifecycle := func(kind string, status team.TaskStatus, occurrence int, extra map[string]any) team.RunEvent {
		payload := map[string]any{"id": "1", "agent": "worker", "status": status, "attempt": occurrence}
		for key, value := range extra {
			payload[key] = value
		}
		return team.RunEvent{Type: kind, RunID: runID, TaskID: "1", Payload: jsonBytes(t, payload)}
	}
	start := func(dispatch, occurrence int) team.RunEvent {
		return lifecycle("task_started", team.TaskInProgress, occurrence, map[string]any{"dispatch_attempt": dispatch})
	}
	workerReceipt := team.ExecutionReceipt{RunID: runID, TaskID: "1", Attempt: 1, OccurrenceAttempt: 1, ModelExecutionID: "mx-1", ExitCode: new(0)}
	// replacedReceipt is a later version of workerReceipt: same identity.
	replacedReceipt := workerReceipt
	replacedReceipt.WorkStopReason = "completed"
	leafReceipt := func(modelExecutionID string) team.ExecutionReceipt {
		return team.ExecutionReceipt{
			RunID: runID, TaskID: "1", Attempt: 1, OccurrenceAttempt: 1, ModelExecutionID: modelExecutionID, ExitCode: new(0),
			ResultCollection: &team.ResultCollectionCheckpoint{FanoutLeaf: true, State: team.ResultCollectionCommitted},
		}
	}
	secondReceipt := team.ExecutionReceipt{RunID: runID, TaskID: "1", Attempt: 1, OccurrenceAttempt: 1, ModelExecutionID: "mx-2", ExitCode: new(0)}
	priorTarget := execution.ExecutionTarget{Backend: "ollama", Model: "prior-model"}
	priorModelReceipt := team.ExecutionReceipt{RunID: runID, TaskID: "1", Attempt: 1, OccurrenceAttempt: 1, ModelExecutionID: "mx-prior", ExecutionTarget: priorTarget, ExitCode: new(0)}
	failed := lifecycle("task_failed", team.TaskError, 1, map[string]any{"failure_event": map[string]any{"failure_class": "execution"}})
	tests := []struct {
		name         string
		events       []team.RunEvent
		receipts     []team.ExecutionReceipt
		todoStatus   team.TaskStatus
		wantStatuses []string
		wantClasses  []string // checked when set
		// wantReceiptless lists the statuses inspect task shows as
		// receipt "unavailable"; checked when set.
		wantReceiptless []string
		// wantTargets lists every attempt's execution target; checked when set.
		wantTargets []string
		wantSummary AttemptSummary
		wantHub     int
	}{
		{
			// A retry reset emits task_created and moves the task to pending.
			name:         "a failed dispatch stays failed after the task is requeued",
			events:       []team.RunEvent{start(1, 1), failed, lifecycle("task_created", team.TaskPending, 2, nil)},
			todoStatus:   team.TaskPending,
			wantStatuses: []string{"error"},
			wantSummary:  AttemptSummary{Total: 1, Failed: 1, WithoutReceipt: 1},
			wantHub:      1,
		},
		{
			// The skip belongs to occurrence 2, which never dispatched.
			name:         "a failed dispatch stays failed when the requeued occurrence is skipped",
			events:       []team.RunEvent{start(1, 1), failed, lifecycle("task_created", team.TaskPending, 2, nil), lifecycle("task_skipped", team.TaskSkipped, 2, nil)},
			todoStatus:   team.TaskSkipped,
			wantStatuses: []string{"error"},
			wantClasses:  []string{"execution"},
			wantSummary:  AttemptSummary{Total: 1, Failed: 1, WithoutReceipt: 1},
			wantHub:      1,
		},
		{
			name: "a later occurrence's failure does not fail a dispatch that never ended",
			events: []team.RunEvent{start(1, 1), lifecycle("task_created", team.TaskPending, 2, nil),
				lifecycle("task_blocked", team.TaskBlocked, 2, map[string]any{"failure_event": map[string]any{"failure_class": "policy"}})},
			todoStatus:   team.TaskBlocked,
			wantStatuses: []string{"in_progress"},
			wantClasses:  []string{""},
			wantSummary:  AttemptSummary{Total: 1, WithoutReceipt: 1},
			wantHub:      1,
		},
		{
			name:         "a terminal status with no lifecycle event of its own comes from the task",
			events:       []team.RunEvent{start(1, 1)},
			todoStatus:   team.TaskError,
			wantStatuses: []string{"error"},
			wantClasses:  []string{""},
			wantSummary:  AttemptSummary{Total: 1, Failed: 1, WithoutReceipt: 1},
			wantHub:      1,
		},
		{
			name:         "the requeued occurrence's dispatch is a second attempt",
			events:       []team.RunEvent{start(1, 1), failed, lifecycle("task_created", team.TaskPending, 2, nil), start(1, 2)},
			todoStatus:   team.TaskInProgress,
			wantStatuses: []string{"error", "in_progress"},
			wantSummary:  AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 2},
			wantHub:      2,
		},
		{
			// request_agent starts its child when delegating it, and the
			// runtime transport starts it again with the same identity.
			name:         "a repeated start of the open dispatch is one attempt",
			events:       []team.RunEvent{start(1, 1), start(1, 1)},
			todoStatus:   team.TaskInProgress,
			wantStatuses: []string{"in_progress"},
			wantSummary:  AttemptSummary{Total: 1, WithoutReceipt: 1},
			wantHub:      2, // the hub keeps both starts as ambiguous rows
		},
		{
			name:         "the same dispatch number after a terminal outcome is a new attempt",
			events:       []team.RunEvent{start(1, 1), failed, start(1, 1)},
			todoStatus:   team.TaskInProgress,
			wantStatuses: []string{"error", "in_progress"},
			wantSummary:  AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 2},
			wantHub:      2,
		},
		{
			name:         "a receipt for the redispatch leaves the earlier failed dispatch receiptless",
			events:       []team.RunEvent{start(1, 1), failed, start(1, 1), lifecycle("task_completed", team.TaskDone, 1, nil)},
			receipts:     []team.ExecutionReceipt{{RunID: runID, TaskID: "1", Attempt: 1, OccurrenceAttempt: 1, ExitCode: new(0)}},
			todoStatus:   team.TaskDone,
			wantStatuses: []string{"error", "done"},
			wantSummary:  AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 1},
			wantHub:      2,
		},
		{
			// An isolated worker's dispatch recorded a receipt, the task was
			// reset for resume in the same occurrence, and the new dispatch,
			// whose events still carry the old receipt, is running.
			name: "a redispatch after a resume reset is a new attempt the earlier receipt does not cover",
			events: []team.RunEvent{
				start(1, 1),
				lifecycle("task_paused", team.TaskPaused, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_created", team.TaskPending, 1, map[string]any{"reset_for_resume": true, "execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_started", team.TaskInProgress, 1, map[string]any{"dispatch_attempt": 1, "execution_receipt": workerReceipt, "execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
			},
			receipts:        []team.ExecutionReceipt{workerReceipt},
			todoStatus:      team.TaskInProgress,
			wantStatuses:    []string{"paused", "in_progress"},
			wantReceiptless: []string{"in_progress"},
			wantSummary:     AttemptSummary{Total: 2, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			// The earlier dispatch's receipt names another model. The hub
			// matches it by dispatch number; the redispatch reports the
			// target its own task_started recorded.
			name: "a receiptless redispatch reports its own execution target, not the earlier receipt's",
			events: []team.RunEvent{
				lifecycle("task_started", team.TaskInProgress, 1, map[string]any{"dispatch_attempt": 1, "execution_target": priorTarget}),
				lifecycle("task_paused", team.TaskPaused, 1, map[string]any{"execution_target": priorTarget, "execution_receipts": []team.ExecutionReceipt{priorModelReceipt}}),
				lifecycle("task_created", team.TaskPending, 1, map[string]any{"reset_for_resume": true, "execution_receipts": []team.ExecutionReceipt{priorModelReceipt}}),
				lifecycle("task_started", team.TaskInProgress, 1, map[string]any{"dispatch_attempt": 1, "execution_target": primaryTarget(), "execution_receipts": []team.ExecutionReceipt{priorModelReceipt}}),
			},
			receipts:        []team.ExecutionReceipt{priorModelReceipt},
			todoStatus:      team.TaskInProgress,
			wantStatuses:    []string{"paused", "in_progress"},
			wantTargets:     []string{priorTarget.String(), primaryTarget().String()},
			wantReceiptless: []string{"in_progress"},
			wantSummary:     AttemptSummary{Total: 2, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			name:         "an attempt whose events record no target reports none",
			events:       []team.RunEvent{start(1, 1), failed, start(1, 1), lifecycle("task_completed", team.TaskDone, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{priorModelReceipt}})},
			receipts:     []team.ExecutionReceipt{priorModelReceipt},
			todoStatus:   team.TaskDone,
			wantStatuses: []string{"error", "done"},
			wantTargets:  []string{"", ""},
			wantSummary:  AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 1},
			wantHub:      2,
		},
		{
			name: "the redispatch's own receipt covers it and the earlier receipt keeps the first dispatch",
			events: []team.RunEvent{
				start(1, 1),
				lifecycle("task_paused", team.TaskPaused, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_created", team.TaskPending, 1, map[string]any{"reset_for_resume": true}),
				lifecycle("task_started", team.TaskInProgress, 1, map[string]any{"dispatch_attempt": 1, "execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_completed", team.TaskDone, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt, secondReceipt}}),
			},
			receipts:     []team.ExecutionReceipt{workerReceipt, secondReceipt},
			todoStatus:   team.TaskDone,
			wantStatuses: []string{"paused", "done"},
			wantSummary:  AttemptSummary{Total: 2},
			wantHub:      2,
		},
		{
			// The redispatch runs the same model execution, so its receipt
			// replaces the paused dispatch's under one identity. The retained
			// receipt is the version the redispatch recorded.
			name: "a redispatch that replaces the receipt under the same identity owns the retained one",
			events: []team.RunEvent{
				start(1, 1),
				lifecycle("task_paused", team.TaskPaused, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_created", team.TaskPending, 1, map[string]any{"reset_for_resume": true, "execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_started", team.TaskInProgress, 1, map[string]any{"dispatch_attempt": 1, "execution_receipt": workerReceipt, "execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_completed", team.TaskDone, 1, map[string]any{"execution_receipt": replacedReceipt, "execution_receipts": []team.ExecutionReceipt{replacedReceipt}}),
			},
			receipts:        []team.ExecutionReceipt{replacedReceipt},
			todoStatus:      team.TaskDone,
			wantStatuses:    []string{"paused", "done"},
			wantReceiptless: []string{"paused"},
			wantSummary:     AttemptSummary{Total: 2, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			// Later events of one dispatch carry richer snapshots of its
			// receipt; that does not hand the receipt to anyone else.
			name: "a dispatch that updates its own receipt keeps it",
			events: []team.RunEvent{
				start(1, 1), failed, start(1, 1),
				lifecycle("task_verifying", team.TaskVerifying, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_completed", team.TaskDone, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{replacedReceipt}}),
			},
			receipts:        []team.ExecutionReceipt{replacedReceipt},
			todoStatus:      team.TaskDone,
			wantStatuses:    []string{"error", "done"},
			wantReceiptless: []string{"error"},
			wantSummary:     AttemptSummary{Total: 2, Failed: 1, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			// The redispatch fans out: each leaf checkpoints its own receipt
			// on the task. Both belong to the redispatch, so neither covers
			// the earlier dispatch that was reset without a receipt.
			name: "fanout leaf receipts of a redispatch do not cover the earlier receiptless dispatch",
			events: []team.RunEvent{
				start(1, 1),
				lifecycle("task_created", team.TaskPending, 1, map[string]any{"reset_for_resume": true}),
				start(1, 1),
				lifecycle(string(team.EventTaskResultCollectionCheckpointed), "", 1, map[string]any{"execution_receipt": leafReceipt("mx-leaf-1")}),
				lifecycle(string(team.EventTaskResultCollectionCheckpointed), "", 1, map[string]any{"execution_receipt": leafReceipt("mx-leaf-2")}),
			},
			receipts:        []team.ExecutionReceipt{leafReceipt("mx-leaf-1"), leafReceipt("mx-leaf-2")},
			todoStatus:      team.TaskInProgress,
			wantStatuses:    []string{"in_progress", "in_progress"},
			wantReceiptless: []string{"in_progress"},
			wantSummary:     AttemptSummary{Total: 3, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			// Plan first: the planning dispatch ends planned, and approval
			// launches the work as a separate execution with the same
			// dispatch number and model execution, so its receipt replaces
			// the planning one.
			name: "execution after an approved plan is a second attempt that owns the replaced receipt",
			events: []team.RunEvent{
				start(1, 1),
				lifecycle("task_planned", team.TaskPlanned, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_started", team.TaskInProgress, 1, map[string]any{"dispatch_attempt": 1, "execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_completed", team.TaskDone, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{replacedReceipt}}),
			},
			receipts:        []team.ExecutionReceipt{replacedReceipt},
			todoStatus:      team.TaskDone,
			wantStatuses:    []string{"planned", "done"},
			wantReceiptless: []string{"planned"},
			wantSummary:     AttemptSummary{Total: 2, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			name: "execution after an approved plan is a second attempt while it is still running",
			events: []team.RunEvent{
				start(1, 1),
				lifecycle("task_planned", team.TaskPlanned, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
				lifecycle("task_started", team.TaskInProgress, 1, map[string]any{"dispatch_attempt": 1, "execution_receipts": []team.ExecutionReceipt{workerReceipt}}),
			},
			receipts:        []team.ExecutionReceipt{workerReceipt},
			todoStatus:      team.TaskInProgress,
			wantStatuses:    []string{"planned", "in_progress"},
			wantReceiptless: []string{"in_progress"},
			wantSummary:     AttemptSummary{Total: 2, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			name:         "a start after the dispatch paused is a new attempt",
			events:       []team.RunEvent{start(1, 1), lifecycle("task_paused", team.TaskPaused, 1, nil), start(1, 1)},
			todoStatus:   team.TaskInProgress,
			wantStatuses: []string{"paused", "in_progress"},
			wantSummary:  AttemptSummary{Total: 2, WithoutReceipt: 2},
			wantHub:      2,
		},
		{
			name:            "a failed dispatch stays failed after a resume reset in the same occurrence",
			events:          []team.RunEvent{start(1, 1), failed, lifecycle("task_created", team.TaskPending, 1, map[string]any{"reset_for_resume": true})},
			todoStatus:      team.TaskPending,
			wantStatuses:    []string{"error"},
			wantReceiptless: []string{"error"},
			wantSummary:     AttemptSummary{Total: 1, Failed: 1, WithoutReceipt: 1},
			wantHub:         1,
		},
		{
			name: "two receipts recorded by one dispatch do not cover an earlier failed one",
			events: []team.RunEvent{
				start(1, 1), failed, start(1, 1),
				lifecycle("task_completed", team.TaskDone, 1, map[string]any{"execution_receipts": []team.ExecutionReceipt{workerReceipt, secondReceipt}}),
			},
			receipts:        []team.ExecutionReceipt{workerReceipt, secondReceipt},
			todoStatus:      team.TaskDone,
			wantStatuses:    []string{"error", "done"},
			wantReceiptless: []string{"error"},
			wantSummary:     AttemptSummary{Total: 3, Failed: 1, WithoutReceipt: 1},
			wantHub:         2,
		},
		{
			name:         "a receipt for a child started twice covers its one attempt",
			events:       []team.RunEvent{start(1, 1), start(1, 1), lifecycle("task_completed", team.TaskDone, 1, nil)},
			receipts:     []team.ExecutionReceipt{{RunID: runID, TaskID: "1", Attempt: 1, OccurrenceAttempt: 1, ExitCode: new(0)}},
			todoStatus:   team.TaskDone,
			wantStatuses: []string{"done"},
			wantSummary:  AttemptSummary{Total: 1},
			wantHub:      2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := make([]IndexedEvent, len(tt.events))
			for i, event := range tt.events {
				event.ID = "evt-" + string(rune('a'+i))
				events[i] = IndexedEvent{Ordinal: int64(i + 1), Event: event}
			}
			tasks := []*team.TodoItem{{ID: "1", Status: tt.todoStatus, ExecutionReceipts: tt.receipts}}
			views, err := runLifecycleAttempts(t.Context(), tasks, events, runID)
			if err != nil {
				t.Fatal(err)
			}
			statuses, classes, targets := make([]string, len(views)), make([]string, len(views)), make([]string, len(views))
			for i, attempt := range views {
				statuses[i], classes[i], targets[i] = attempt.view.TaskStatus, attempt.view.FailureClass, attempt.view.ExecutionTarget
			}
			if tt.wantTargets != nil && !reflect.DeepEqual(targets, tt.wantTargets) {
				t.Fatalf("execution targets = %v, want %v", targets, tt.wantTargets)
			}
			if tt.wantReceiptless != nil {
				var receiptless []string
				for _, view := range receiptlessAttempts(tasks[0], runID, views) {
					receiptless = append(receiptless, view.TaskStatus)
				}
				if !reflect.DeepEqual(receiptless, tt.wantReceiptless) {
					t.Fatalf("receiptless statuses = %v, want %v", receiptless, tt.wantReceiptless)
				}
			}
			if !reflect.DeepEqual(statuses, tt.wantStatuses) {
				t.Fatalf("statuses = %v, want %v", statuses, tt.wantStatuses)
			}
			if tt.wantClasses != nil && !reflect.DeepEqual(classes, tt.wantClasses) {
				t.Fatalf("failure classes = %v, want %v", classes, tt.wantClasses)
			}
			if got := summarizeAttempts(tasks, runID, views); got != tt.wantSummary {
				t.Fatalf("summary = %+v, want %+v", got, tt.wantSummary)
			}
			if hub := ProjectWorkerAttempts(tasks, events, time.Time{}); len(hub) != tt.wantHub {
				t.Fatalf("worker hub attempts = %d, want %d", len(hub), tt.wantHub)
			}
		})
	}
}

// TestApplyWinningAttemptsRequiresARecordedReceipt covers a dispatch number
// reused after a failure: the winner is the receipt, never the attempt that
// has none, even when a legacy receipt carries no model execution ID.
func TestApplyWinningAttemptsRequiresARecordedReceipt(t *testing.T) {
	receiptless := AttemptData{Attempt: 1, Receipt: AttemptReceiptUnavailable, Status: "error"}
	recorded := func(attempt int, modelExecutionID string) AttemptData {
		return AttemptData{Attempt: attempt, Receipt: AttemptReceiptRecorded, ModelExecutionID: modelExecutionID}
	}
	tests := []struct {
		name     string
		attempts []AttemptData
		winning  auditverify.ReceiptRef
		want     []bool
	}{
		{
			name:     "legacy receipt without a model execution ID",
			attempts: []AttemptData{receiptless, recorded(1, "")},
			winning:  auditverify.ReceiptRef{Attempt: 1},
			want:     []bool{false, true},
		},
		{
			name:     "receipt with a model execution ID",
			attempts: []AttemptData{receiptless, recorded(1, "mx-1"), recorded(1, "mx-2")},
			winning:  auditverify.ReceiptRef{Attempt: 1, ModelExecutionID: "mx-2"},
			want:     []bool{false, false, true},
		},
		{
			name:     "no winner",
			attempts: []AttemptData{receiptless, recorded(1, "")},
			winning:  auditverify.ReceiptRef{},
			want:     []bool{false, false},
		},
		{
			name:     "only an attempt without a receipt",
			attempts: []AttemptData{receiptless},
			winning:  auditverify.ReceiptRef{Attempt: 1},
			want:     []bool{false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := TaskData{TaskID: "1", Attempts: slices.Clone(tt.attempts)}
			applyWinningAttempts(&data, []auditverify.TaskAttemptHistory{{TaskID: "other"}, {TaskID: "1", Winning: tt.winning}})
			got := make([]bool, len(data.Attempts))
			for i, attempt := range data.Attempts {
				got[i] = attempt.Winning
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("winning = %v, want %v", got, tt.want)
			}
		})
	}
}
