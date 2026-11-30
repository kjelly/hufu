package team

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func intPtr(i int) *int { return &i }

func TestValidateOnFailureTargets(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		tasks   []TaskDef
		wantErr bool
	}{
		{
			name:    "no on_failure",
			tasks:   []TaskDef{{Agent: "a"}, {Agent: "b", DependsOn: []int{0}}},
			wantErr: false,
		},
		{
			name:    "self target",
			tasks:   []TaskDef{{Agent: "a", OnFailure: intPtr(0)}},
			wantErr: false,
		},
		{
			name: "direct ancestor",
			tasks: []TaskDef{
				{Agent: "build"},
				{Agent: "test", DependsOn: []int{0}, OnFailure: intPtr(0)},
			},
			wantErr: false,
		},
		{
			name: "transitive ancestor",
			tasks: []TaskDef{
				{Agent: "gen"},
				{Agent: "build", DependsOn: []int{0}},
				{Agent: "test", DependsOn: []int{1}, OnFailure: intPtr(0)},
			},
			wantErr: false,
		},
		{
			name: "out of range",
			tasks: []TaskDef{
				{Agent: "a", OnFailure: intPtr(5)},
			},
			wantErr: true,
		},
		{
			name: "negative index",
			tasks: []TaskDef{
				{Agent: "a", OnFailure: intPtr(-1)},
			},
			wantErr: true,
		},
		{
			name: "unrelated task",
			tasks: []TaskDef{
				{Agent: "a"},
				{Agent: "b", OnFailure: intPtr(0)}, // b does not depend on a
			},
			wantErr: true,
		},
		{
			name: "descendant instead of ancestor",
			tasks: []TaskDef{
				{Agent: "build", OnFailure: intPtr(1)}, // points at its own dependent
				{Agent: "test", DependsOn: []int{0}},
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateOnFailureTargets(tc.tasks)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateOnFailureTargets() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestTodoListResetForRetry(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		fromStatus TaskStatus
	}{
		{name: "resets done task", fromStatus: TaskDone},
		{name: "resets errored task", fromStatus: TaskError},
		{name: "resets in-progress task", fromStatus: TaskInProgress},
		{name: "resets verifying task", fromStatus: TaskVerifying},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tl := &TodoList{}
			tl.AddBatch([]TodoSpec{{Agent: "a", Desc: "task", Verify: "test -f out.txt"}})
			tl.UpdateStatus("1", TaskInProgress, "")
			if tc.fromStatus != TaskInProgress {
				tl.UpdateStatus("1", tc.fromStatus, "finished")
			}
			if tc.fromStatus == TaskDone || tc.fromStatus == TaskError || tc.fromStatus == TaskVerifying {
				tl.UpdateStatusAndOutput("1", tc.fromStatus, "finished", "artifact")
				_ = tl.SetVerificationResult("1", &VerificationResult{Command: "test -f out.txt", ExitCode: 0})
			}

			tl.ResetForRetry("1", "reset by DAG retry")

			item := tl.Items()[0]
			if item.Status != TaskPending {
				t.Errorf("expected status pending after reset, got %s", item.Status)
			}
			if item.Retries != 1 {
				t.Errorf("expected retries 1 after reset, got %d", item.Retries)
			}
			if !item.StartedAt.IsZero() || !item.EndedAt.IsZero() {
				t.Errorf("expected timing cleared, got started=%v ended=%v", item.StartedAt, item.EndedAt)
			}
			if item.Detail != "reset by DAG retry" {
				t.Errorf("expected reset detail, got %q", item.Detail)
			}
			if item.Output != "" {
				t.Errorf("expected output cleared, got %q", item.Output)
			}
			if item.VerifyResult != nil {
				t.Errorf("expected verification result cleared, got %#v", item.VerifyResult)
			}

			// The re-run must be able to go Pending -> InProgress -> Done again.
			tl.UpdateStatus("1", TaskInProgress, "")
			if tl.Items()[0].Status != TaskInProgress {
				t.Errorf("expected in_progress after relaunch, got %s", tl.Items()[0].Status)
			}
			if tl.Items()[0].StartedAt.IsZero() {
				t.Error("expected StartedAt re-stamped on relaunch")
			}
			tl.UpdateStatus("1", TaskDone, "")
			if tl.Items()[0].Status != TaskDone {
				t.Errorf("expected done after relaunch, got %s", tl.Items()[0].Status)
			}
		})
	}
}

func TestMarkStrandedBlocksDependentWithProducerVerifierEvidence(t *testing.T) {
	t.Parallel()
	coord := &Coordinator{taskTracker: NewTaskTracker(), reportStatus: func(StatusEvent) {}}
	tasks := []TaskDef{{Agent: "builder"}, {Agent: "tester", DependsOn: []int{0}}}
	items := coord.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "builder", Desc: "produce artifact"}, {Agent: "tester", Desc: "consume artifact"}})
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskError, "deliverable verification failed")
	if err := coord.taskTracker.TodoList().SetVerificationResult(items[0].ID, &VerificationResult{Command: "test -f artifact", ExitCode: 1, Stderr: "artifact missing"}); err != nil {
		t.Fatal(err)
	}

	s := mustNewDAGScheduler(t, coord, tasks, items, nil)
	s.states[0] = TaskError
	s.markStranded()

	dependent := coord.taskTracker.TodoList().Items()[1]
	if dependent.Status != TaskBlocked {
		t.Fatalf("dependent status = %s, want %s", dependent.Status, TaskBlocked)
	}
	for _, want := range []string{"producer_task_id=" + items[0].ID, "verifier_command=\"test -f artifact\"", "verifier_exit_code=1"} {
		if !strings.Contains(dependent.Detail, want) {
			t.Fatalf("dependent detail = %q, missing %q", dependent.Detail, want)
		}
	}
	if dependent.FailureEvent == nil || !strings.Contains(dependent.FailureEvent.Summary, "producer_task_id="+items[0].ID) {
		t.Fatalf("dependent failure event = %#v, want producer evidence", dependent.FailureEvent)
	}
	if s.results[1].err == nil || !strings.Contains(s.results[1].err.Error(), "blocked") {
		t.Fatalf("dependent result = %#v, want blocked error", s.results[1])
	}

	workspace := t.TempDir()
	if err := SaveSession(workspace, &SessionData{Tasks: coord.taskTracker.TodoList().Items()}); err != nil {
		t.Fatal(err)
	}
	reloaded := LoadSession(workspace)
	if reloaded == nil || len(reloaded.Tasks) != 2 {
		t.Fatalf("reloaded session = %#v, want both tasks", reloaded)
	}
	blocked := reloaded.Tasks[1]
	if blocked.Status != TaskBlocked || blocked.FailureEvent == nil || !strings.Contains(blocked.FailureEvent.Summary, "producer_task_id="+items[0].ID) {
		t.Fatalf("reloaded blocked dependent = %#v, want durable producer evidence", blocked)
	}
}

func TestResetTaskAllowsFirstExecutionOfNonReplayablePendingTask(t *testing.T) {
	t.Parallel()
	coord := &Coordinator{taskTracker: NewTaskTracker(), reportStatus: func(StatusEvent) {}, taskCache: newDefaultTaskCache(taskCacheDependencies{}), maxConcurrent: 1}
	tasks := []TaskDef{
		{Agent: "repair", Kind: TaskKindRepair, Advances: []string{"build"}, SideEffect: SideEffectExternalWrite, Recovery: RecoveryManual},
	}
	items := coord.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "repair", Desc: "repair", Kind: TaskKindRepair, Advances: []string{"build"}},
	})
	s := mustNewDAGScheduler(t, coord, tasks, items, nil)

	_ = s.resetTask(context.Background(), 0, "criterion retry routed")
	if s.states[0] != TaskPending {
		t.Fatalf("first execution of pending non-replayable task was blocked: %s", s.states[0])
	}
	if got := coord.taskTracker.TodoList().Items()[0].Status; got != TaskPending {
		t.Fatalf("todo status changed before first execution: %s", got)
	}
}

func TestInvalidateTaskCache(t *testing.T) {
	t.Parallel()
	c := &Coordinator{
		taskCache: newDefaultTaskCache(taskCacheDependencies{}),
	}
	ctx := context.Background()

	c.storeTaskCache("builder", "compile the project", "old output")
	c.storeTaskCache("builder", "another task", "keep me")
	c.storeTaskCache("tester", "compile the project", "different agent")

	if out, ok := c.lookupTaskCache(ctx, "builder", "compile the project"); !ok || out != "old output" {
		t.Fatalf("expected cache hit before invalidation, got ok=%v out=%q", ok, out)
	}

	// Normalization must match lookupTaskCache: case and whitespace insensitive.
	c.invalidateTaskCache("builder", "  Compile   THE project ")

	if _, ok := c.lookupTaskCache(ctx, "builder", "compile the project"); ok {
		t.Error("expected cache miss after invalidation")
	}
	if out, ok := c.lookupTaskCache(ctx, "builder", "another task"); !ok || out != "keep me" {
		t.Errorf("expected unrelated entry preserved, got ok=%v out=%q", ok, out)
	}
	if out, ok := c.lookupTaskCache(ctx, "tester", "compile the project"); !ok || out != "different agent" {
		t.Errorf("expected other agent's entry preserved, got ok=%v out=%q", ok, out)
	}

	// A re-run after invalidation stores fresh output and is served again.
	c.storeTaskCache("builder", "compile the project", "fresh output")
	if out, ok := c.lookupTaskCache(ctx, "builder", "compile the project"); !ok || out != "fresh output" {
		t.Errorf("expected fresh output after re-store, got ok=%v out=%q", ok, out)
	}
}

func TestExecuteTasksDefaultsMaxRetriesForOnFailure(t *testing.T) {
	t.Parallel()
	// Mirrors the defaulting logic in ExecuteTasks: on_failure without
	// max_retries must still trigger at least one retry.
	tasks := []TaskDef{
		{Agent: "build"},
		{Agent: "test", DependsOn: []int{0}, OnFailure: intPtr(0)},
	}
	for i := range tasks {
		if tasks[i].OnFailure != nil && tasks[i].MaxRetries < 1 {
			tasks[i].MaxRetries = 1
		}
	}
	if tasks[1].MaxRetries != 1 {
		t.Errorf("expected MaxRetries defaulted to 1, got %d", tasks[1].MaxRetries)
	}
	if tasks[0].MaxRetries != 0 {
		t.Errorf("expected task without on_failure untouched, got %d", tasks[0].MaxRetries)
	}
}

func TestResetForRetryTimingReclock(t *testing.T) {
	t.Parallel()
	tl := &TodoList{}
	tl.AddBatch([]TodoSpec{{Agent: "a", Desc: "task"}})
	tl.UpdateStatus("1", TaskInProgress, "")
	firstStart := tl.Items()[0].StartedAt
	tl.UpdateStatus("1", TaskDone, "")

	time.Sleep(2 * time.Millisecond)
	tl.ResetForRetry("1", "")
	tl.UpdateStatus("1", TaskInProgress, "")

	secondStart := tl.Items()[0].StartedAt
	if !secondStart.After(firstStart) {
		t.Errorf("expected fresh StartedAt after reset, first=%v second=%v", firstStart, secondStart)
	}
}

func TestCriterionRetryRoutingHonorsTaskRetriesAndBudget(t *testing.T) {
	t.Parallel()
	coord := &Coordinator{
		taskTracker:  NewTaskTracker(),
		reportStatus: func(StatusEvent) {},
		sessionData:  NewSession(),
		taskCache:    newDefaultTaskCache(taskCacheDependencies{}),
	}
	coord.sessionData.CriterionResults = []CriterionResult{{ID: "build", State: CriterionFailed}}
	tasks := []TaskDef{
		{Agent: "worker", Kind: TaskKindOutcome, Advances: []string{"build"}},
		{Agent: "repair", Kind: TaskKindRepair, Advances: []string{"build"}, MaxRetries: 1},
	}
	items := coord.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "worker", Desc: "outcome", Kind: TaskKindOutcome, Advances: []string{"build"}},
		{Agent: "repair", Desc: "repair", Kind: TaskKindRepair, Advances: []string{"build"}},
	})
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskInProgress, "running")
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskDone, "done")
	coord.taskTracker.TodoList().UpdateStatus(items[1].ID, TaskInProgress, "running")
	coord.taskTracker.TodoList().UpdateStatus(items[1].ID, TaskDone, "done")
	s := mustNewDAGScheduler(t, coord, tasks, items, nil)
	s.states[0], s.states[1] = TaskDone, TaskDone
	s.criterionRetryBudget = 1
	t.Cleanup(func() {
		s.dispatchStopped = true
		s.drainInProgress()
	})

	if !s.routeCriterionRetry(t.Context(), 0, []string{"build"}) {
		t.Fatal("first matching remediation should be routed")
	}
	// Routing admits a real task goroutine, even for this minimal coordinator.
	// Its final projection must finish before inspecting or reusing the target.
	s.drainInProgress()
	if s.criterionRetryUsed != 1 || s.criterionRetryCounts[1] != 1 || s.retries[1] != 1 {
		t.Fatalf("retry accounting mismatch: used=%d counts=%v retries=%v", s.criterionRetryUsed, s.criterionRetryCounts, s.retries)
	}
	// The global budget prevents a second route after the admitted task drains;
	// this is the cycle breaker for mutually matching tasks.
	if s.routeCriterionRetry(t.Context(), 0, []string{"build"}) {
		t.Fatal("criterion retry budget should prevent an unbounded second route")
	}
}

func TestCriterionRetryRoutingHonorsMaxRetriesAfterBudgetReset(t *testing.T) {
	t.Parallel()
	coord := &Coordinator{taskTracker: NewTaskTracker(), reportStatus: func(StatusEvent) {}, sessionData: NewSession(), taskCache: newDefaultTaskCache(taskCacheDependencies{})}
	coord.sessionData.CriterionResults = []CriterionResult{{ID: "build", State: CriterionFailed}}
	tasks := []TaskDef{
		{Agent: "worker", Kind: TaskKindOutcome, Advances: []string{"build"}},
		{Agent: "repair", Kind: TaskKindRepair, Advances: []string{"build"}, MaxRetries: 1},
	}
	items := coord.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "worker", Desc: "outcome", Kind: TaskKindOutcome, Advances: []string{"build"}},
		{Agent: "repair", Desc: "repair", Kind: TaskKindRepair, Advances: []string{"build"}},
	})
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskInProgress, "running")
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskDone, "done")
	coord.taskTracker.TodoList().UpdateStatus(items[1].ID, TaskInProgress, "running")
	coord.taskTracker.TodoList().UpdateStatus(items[1].ID, TaskDone, "done")
	s := mustNewDAGScheduler(t, coord, tasks, items, nil)
	s.states[0], s.states[1] = TaskDone, TaskDone
	s.criterionRetryBudget = 3
	t.Cleanup(func() {
		s.dispatchStopped = true
		s.drainInProgress()
	})
	if !s.routeCriterionRetry(t.Context(), 0, []string{"build"}) {
		t.Fatal("first remediation route should succeed")
	}
	// Wait for the admitted worker's final projection before simulating another
	// completion. Otherwise it can overwrite the same Todo while the second
	// route reads its persisted retry count.
	s.drainInProgress()
	s.states[1] = TaskDone
	if s.routeCriterionRetry(t.Context(), 0, []string{"build"}) {
		t.Fatal("target MaxRetries=1 should prevent a second reset")
	}
}

func TestSchedulerUsesCurrentCriterionProgress(t *testing.T) {
	for _, tc := range []struct {
		name            string
		progress        TaskProgress
		wantEvaluations int
		wantRoute       bool
	}{
		{name: "already advanced", progress: ProgressAdvanced},
		{name: "evaluated without progress", progress: ProgressNoChange, wantRoute: true},
		{name: "unassessed completion", progress: ProgressUnknown, wantEvaluations: 1, wantRoute: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t)
			c.sessionData = NewSession()
			c.sessionData.CriterionResults = []CriterionResult{{ID: "build", State: CriterionFailed}}
			c.acceptanceSpec = &AcceptanceSpec{Criteria: []AcceptanceCriterion{{ID: "build", Verify: VerificationSpec{Type: VerifyCommandExit, Command: "false"}}}}
			var evaluations int
			c.reportStatus = func(event StatusEvent) {
				if event.Type == "reliability_metrics" {
					evaluations++
				}
			}
			tasks := []TaskDef{
				{Agent: "worker", Kind: TaskKindOutcome, Advances: []string{"build"}},
				{Agent: "worker", Kind: TaskKindRepair, Advances: []string{"build"}, MaxRetries: 1},
			}
			list := c.taskTracker.TodoList()
			items := list.AddBatch([]TodoSpec{
				{Agent: "worker", Desc: "outcome", Kind: TaskKindOutcome, Advances: []string{"build"}},
				{Agent: "worker", Desc: "repair", Kind: TaskKindRepair, Advances: []string{"build"}},
			})
			if err := c.CommitTaskTransition(t.Context(), items[0].ID, TaskPending, TaskInProgress, "working", "", nil); err != nil {
				t.Fatal(err)
			}
			if err := list.SetProgress(items[0].ID, ProgressUnknown, nil); err != nil {
				t.Fatal(err)
			}
			scheduler := mustNewDAGScheduler(t, c, tasks, list.Items(), nil)
			scheduler.states[0] = TaskDone
			scheduler.criterionRetryBudget = 1
			scheduler.dispatchStopped = true
			if err := c.CommitTaskTransition(t.Context(), items[0].ID, TaskInProgress, TaskDone, "verified", "", nil); err != nil {
				t.Fatal(err)
			}
			if err := list.SetProgress(items[0].ID, tc.progress, nil); err != nil {
				t.Fatal(err)
			}
			if routed := scheduler.routeNoProgressCriterionRetry(t.Context(), 0); routed != tc.wantRoute || evaluations != tc.wantEvaluations {
				t.Fatalf("scheduler routed=%t and evaluated=%d, want routed=%t and evaluated=%d", routed, evaluations, tc.wantRoute, tc.wantEvaluations)
			}
			if tc.progress == ProgressAdvanced && todoByID(t, c, items[0].ID).Progress != ProgressAdvanced {
				t.Fatal("scheduler replaced already committed criterion progress")
			}
			if tc.wantRoute && scheduler.routeNoProgressCriterionRetry(t.Context(), 0) {
				t.Fatal("scheduler exceeded its remediation budget")
			}
		})
	}
}

func TestDAGSchedulerRoutesSuccessfulNoProgressWithBoundedBudget(t *testing.T) {
	t.Parallel()
	coord := &Coordinator{
		taskTracker:   NewTaskTracker(),
		reportStatus:  func(StatusEvent) {},
		sessionData:   NewSession(),
		taskCache:     newDefaultTaskCache(taskCacheDependencies{}),
		maxConcurrent: 1,
	}
	coord.sessionData.CriterionResults = []CriterionResult{{ID: "build", State: CriterionFailed}}
	tasks := []TaskDef{
		{Agent: "worker", Kind: TaskKindOutcome, Advances: []string{"build"}},
		{Agent: "repair", Kind: TaskKindRepair, Advances: []string{"build"}, MaxRetries: 1},
	}
	items := coord.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "worker", Desc: "outcome", Kind: TaskKindOutcome, Advances: []string{"build"}},
		{Agent: "repair", Desc: "repair", Kind: TaskKindRepair, Advances: []string{"build"}},
	})
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskInProgress, "running")
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskDone, "done")
	items[0].Progress = ProgressNoChange
	coord.taskTracker.TodoList().UpdateStatus(items[1].ID, TaskInProgress, "running")
	coord.taskTracker.TodoList().UpdateStatus(items[1].ID, TaskDone, "done")
	s := mustNewDAGScheduler(t, coord, tasks, items, nil)
	s.states[0], s.states[1], s.inProgress = TaskInProgress, TaskDone, 1
	s.criterionRetryBudget = 1
	t.Cleanup(func() {
		s.dispatchStopped = true
		s.drainInProgress()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // prevent the newly routed task from doing external work
	s.handleEvent(ctx, agentTaskResult{idx: 0, agentName: "worker"})
	if s.criterionRetryUsed != 1 || s.criterionRetryCounts[1] != 1 {
		t.Fatalf("successful no-progress event did not consume bounded route: used=%d counts=%v", s.criterionRetryUsed, s.criterionRetryCounts)
	}
	select {
	case result := <-s.eventCh:
		s.settleDrainedResult(result)
	case <-time.After(time.Second):
		t.Fatal("routed task did not terminate after canceled context")
	}
	if s.routeCriterionRetry(ctx, 0, []string{"build"}) {
		t.Fatal("second route must be blocked by scheduler budget")
	}
}

func TestStrandedDependentKeepsDelegationOpenAndReportsProducerOutcome(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		producerStatus TaskStatus
		wantDetail     string
	}{
		{name: "failed producer", producerStatus: TaskError, wantDetail: "producer_status=error"},
		{name: "blocked producer", producerStatus: TaskBlocked, wantDetail: "producer_status=blocked"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			coord := &Coordinator{taskTracker: NewTaskTracker(), reportStatus: func(StatusEvent) {}}
			tasks := []TaskDef{{Agent: "builder"}, {Agent: "tester", DependsOn: []int{0}}}
			items := coord.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "builder", Desc: "produce"}, {Agent: "tester", Desc: "consume"}})
			coord.taskTracker.TodoList().UpdateStatus(items[0].ID, test.producerStatus, "producer did not complete")

			s := mustNewDAGScheduler(t, coord, tasks, items, nil)
			// The scheduler records every worker error as TaskError.
			s.states[0] = TaskError
			s.markStranded()

			dependent := coord.taskTracker.TodoList().Items()[1]
			if dependent.Status != TaskBlocked || !strings.Contains(dependent.Detail, test.wantDetail) {
				t.Fatalf("dependent = %s %q, want blocked with %q", dependent.Status, dependent.Detail, test.wantDetail)
			}
			if coord.IsWrapUp() {
				t.Fatal("a dependent that never started put the run into wrap-up")
			}
		})
	}
}

func TestScaleDAGDiamondDependencyAndPartialFailureStranding(t *testing.T) {
	t.Parallel()
	coord := newTestCoordinator(t)
	const workerCount = 16
	totalTasks := 1 + workerCount + 1 // 1 planner (0), 16 workers (1..16), 1 aggregator (17)

	tasks := make([]TaskDef, totalTasks)
	tasks[0] = TaskDef{Agent: "planner", Goal: "plan work"}
	allWorkers := make([]int, workerCount)
	for i := 1; i <= workerCount; i++ {
		tasks[i] = TaskDef{
			Agent:     fmt.Sprintf("worker-%d", i),
			Goal:      fmt.Sprintf("work %d", i),
			DependsOn: []int{0},
		}
		allWorkers[i-1] = i
	}
	tasks[totalTasks-1] = TaskDef{
		Agent:      "aggregator",
		Goal:       "aggregate results",
		DependsOn:  allWorkers,
		OnFailure:  intPtr(0),
		MaxRetries: 2,
	}

	specs := make([]TodoSpec, totalTasks)
	for i := range tasks {
		specs[i] = TodoSpec{Agent: tasks[i].Agent, Desc: tasks[i].Goal}
	}
	items := coord.taskTracker.TodoList().AddBatch(specs)

	s := mustNewDAGScheduler(t, coord, tasks, items, nil)

	if len(s.revDeps[0]) != workerCount {
		t.Fatalf("expected %d reverse dependencies for planner, got %d", workerCount, len(s.revDeps[0]))
	}
	for i := 1; i <= workerCount; i++ {
		if len(s.revDeps[i]) != 1 || s.revDeps[i][0] != totalTasks-1 {
			t.Fatalf("expected reverse dependency to aggregator (%d) for worker %d, got %v", totalTasks-1, i, s.revDeps[i])
		}
	}

	// Phase 1: Planner task succeeds
	s.states[0] = TaskDone
	coord.taskTracker.TodoList().UpdateStatus(items[0].ID, TaskDone, "planner finished")

	// Phase 2: Workers 1..15 succeed; worker 16 fails with TaskError
	for i := 1; i < workerCount; i++ {
		s.states[i] = TaskDone
		coord.taskTracker.TodoList().UpdateStatus(items[i].ID, TaskDone, "worker completed")
	}
	failingWorkerIdx := workerCount
	s.states[failingWorkerIdx] = TaskError
	coord.taskTracker.TodoList().UpdateStatus(items[failingWorkerIdx].ID, TaskError, "unrecoverable worker failure")
	s.results[failingWorkerIdx] = agentTaskResult{
		agentName: tasks[failingWorkerIdx].Agent,
		todoID:    items[failingWorkerIdx].ID,
		task:      tasks[failingWorkerIdx].Goal,
		err:       errors.New("unrecoverable worker failure"),
		idx:       failingWorkerIdx,
	}

	// Phase 3: Mark stranded - aggregator depends on failed worker 16
	s.markStranded()

	aggregatorIdx := totalTasks - 1
	aggregatorItem := coord.taskTracker.TodoList().Items()[aggregatorIdx]
	if s.states[aggregatorIdx] != TaskBlocked {
		t.Fatalf("expected aggregator scheduler state to be TaskBlocked, got %s", s.states[aggregatorIdx])
	}
	if aggregatorItem.Status != TaskBlocked {
		t.Fatalf("expected aggregator todo item to be TaskBlocked, got %s", aggregatorItem.Status)
	}
	if !strings.Contains(aggregatorItem.Detail, "producer_status=error") || !strings.Contains(aggregatorItem.Detail, items[failingWorkerIdx].ID) {
		t.Fatalf("expected aggregator detail to reference failed producer %s, got: %s", items[failingWorkerIdx].ID, aggregatorItem.Detail)
	}
	if coord.IsWrapUp() {
		t.Fatal("stranded tasks without run conclusion must not set wrap-up")
	}

	// Phase 4: resetWave(ctx, 0) simulates DAG level rollback to planner
	ctx := t.Context()
	if err := s.resetWave(ctx, 0); err != nil {
		t.Fatalf("resetWave failed: %v", err)
	}

	// Verify all tasks in the transitive diamond were reset to TaskPending
	for i := 0; i < totalTasks; i++ {
		if s.states[i] != TaskPending {
			t.Fatalf("task %d scheduler state = %s, want TaskPending", i, s.states[i])
		}
		item := coord.taskTracker.TodoList().Items()[i]
		if item.Status != TaskPending {
			t.Fatalf("task %d todo item status = %s, want TaskPending", i, item.Status)
		}
	}
}
