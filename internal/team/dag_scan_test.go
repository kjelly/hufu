package team

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func scanScheduler(t *testing.T, tasks []TaskDef, turns ...scriptedTurn) *dagScheduler {
	t.Helper()
	if len(turns) == 0 {
		turns = []scriptedTurn{textTurn("done")}
	}
	c := newTestCoordinator(t, withWorker(scriptWorker(turns...)), withMaxRetries(0))
	c.maxConcurrent = 1
	specs := make([]TodoSpec, len(tasks))
	for i := range tasks {
		tasks[i].Agent = "worker"
		tasks[i].Goal = fmt.Sprintf("scan task %d", i)
		specs[i] = TodoSpec{Agent: tasks[i].Agent, Desc: tasks[i].Goal}
	}
	items := c.taskTracker.TodoList().AddBatch(specs)
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	t.Cleanup(s.drainInProgress)
	return s
}

// The scheduler owns the slot until it consumes the buffered completion.
// With one permit this exposes admission order without timing worker starts.
func scanCompletion(t *testing.T, s *dagScheduler, want int) agentTaskResult {
	t.Helper()
	if s.inProgress != 1 || len(s.teamSlots) != 1 || s.teamSlots[want] == nil || s.states[want] != TaskInProgress {
		t.Fatalf("want sole admission %d, states=%v slots=%v", want, s.states, s.teamSlots)
	}
	select {
	case res := <-s.eventCh:
		if res.idx != want {
			s.releaseInProgress(res)
			t.Fatalf("completion %d, want %d", res.idx, want)
		}
		return res
	case <-time.After(30 * time.Second):
		t.Fatal("worker did not finish")
		return agentTaskResult{}
	}
}

func TestDAGScanPrefix(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first         TaskDef
		order, bounds []int
	}{
		{"wide", TaskDef{}, []int{0, 1, 2}, []int{1, 2, 3}},
		{"blocked", TaskDef{DependsOn: []int{2}}, []int{1, 2, 0}, []int{0, 0, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := scanScheduler(t, []TaskDef{tc.first, {}, {}})
			s.launchReady(t.Context())
			for step, idx := range tc.order {
				if s.pendingFrom != tc.bounds[step] || slices.Contains(s.states[:s.pendingFrom], TaskPending) {
					t.Fatalf("step %d: scan starts at %d, want %d; states %v", step, s.pendingFrom, tc.bounds[step], s.states)
				}
				s.handleEvent(t.Context(), scanCompletion(t, s, idx))
			}
		})
	}
}

func TestDAGScanRequeue(t *testing.T) {
	for _, action := range []string{"retry", "ancestor", "deferred", CheckpointReplan, CheckpointEscalate} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			s := scanScheduler(t, []TaskDef{{}, {DependsOn: []int{0}}, {}})
			s.launchReady(ctx)
			first := scanCompletion(t, s, 0)
			switch action {
			case "retry", "ancestor":
				// Let the child acquire the slot before rewinding its parent.
				s.handleEvent(ctx, first)
				var err error
				if action == "ancestor" {
					err = s.resetWave(ctx, 0)
				} else {
					err = s.resetTask(ctx, 0, "retry")
				}
				if err != nil {
					t.Fatal(err)
				}
				if s.pendingFrom != 0 || s.states[0] != TaskPending {
					t.Fatalf("reset left lower bound %d, states %v", s.pendingFrom, s.states)
				}
				s.handleEvent(ctx, scanCompletion(t, s, 1))
			case "deferred":
				if err := s.resetWave(ctx, 0); err != nil {
					s.releaseInProgress(first)
					t.Fatal(err)
				}
				s.handleEvent(ctx, first)
				if s.states[0] != TaskInProgress || s.pendingFrom != 1 {
					t.Fatalf("deferred reset did not re-dispatch task 0: states=%v pendingFrom=%d", s.states, s.pendingFrom)
				}
			default:
				// Model the already accepted checkpoint at the event boundary.
				if err := s.coord.commitTaskResetForRetry(ctx, first.todoID, action, nil); err != nil {
					s.releaseInProgress(first)
					t.Fatal(err)
				}
				first.err = checkpointControlError{outcome: CheckpointOutcome{Action: action}}
				s.handleEvent(ctx, first)
			}
			s.handleEvent(ctx, scanCompletion(t, s, 0))
			if action != "retry" {
				s.handleEvent(ctx, scanCompletion(t, s, 1))
			}
			s.handleEvent(ctx, scanCompletion(t, s, 2))
			if !slices.Equal(s.states, []TaskStatus{TaskDone, TaskDone, TaskDone}) || s.inProgress != 0 {
				t.Fatalf("after %s: %v", action, s.states)
			}
		})
	}
}

func TestDAGScanRequeueDuringDrain(t *testing.T) {
	claim := []ResourceClaim{{Resource: "vm", Mode: ResourceExclusive}}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *dagScheduler, res *agentTaskResult)
	}{
		{
			name: "workset wall-clock budget admission",
			setup: func(_ *testing.T, s *dagScheduler, res *agentTaskResult) {
				s.budgetDrain = true
				res.err = budgetAdmissionError{reason: "wall-clock budget exceeded", wallClock: true}
			},
		},
		{
			name: "draining canonical pending",
			setup: func(t *testing.T, s *dagScheduler, res *agentTaskResult) {
				t.Helper()
				if err := s.coord.commitTaskResetForRetry(t.Context(), res.todoID, "draining requeue", nil); err != nil {
					s.releaseInProgress(*res)
					t.Fatal(err)
				}
				s.coord.startWorkflowBudgetDrain("wall-clock budget exceeded")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := scanScheduler(t, []TaskDef{{}, {Resources: claim}, {}})
			s.launchReady(ctx)
			s.handleEvent(ctx, scanCompletion(t, s, 0))
			if s.pendingFrom != 2 || s.states[0] != TaskDone || s.states[1] != TaskInProgress || s.states[2] != TaskPending ||
				s.inProgress != 1 || s.teamSlots[1] == nil || !slices.Contains(s.activeResources[1], claim[0]) {
				t.Fatalf("unexpected pre-drain state: pendingFrom=%d states=%v inProgress=%d slots=%v resources=%v",
					s.pendingFrom, s.states, s.inProgress, s.teamSlots, s.activeResources)
			}

			res := scanCompletion(t, s, 1)
			tc.setup(t, s, &res)
			s.handleEvent(ctx, res)

			assertDrainedPending := func(stage string) {
				t.Helper()
				if !s.draining() {
					t.Fatalf("%s: expected scheduler to be draining", stage)
				}
				if s.states[1] != TaskPending {
					t.Fatalf("%s: states[1]=%s, want pending; states=%v", stage, s.states[1], s.states)
				}
				if s.pendingFrom > 1 || slices.Contains(s.states[:s.pendingFrom], TaskPending) {
					t.Fatalf("%s: pendingFrom=%d left pending task in prefix; states=%v", stage, s.pendingFrom, s.states)
				}
				if s.inProgress != 0 || len(s.teamSlots) != 0 || len(s.sem) != 0 || len(s.activeResources) != 0 {
					t.Fatalf("%s: leaked slot/resource: inProgress=%d slots=%v sem=%d resources=%v",
						stage, s.inProgress, s.teamSlots, len(s.sem), s.activeResources)
				}
				if s.states[2] != TaskPending {
					t.Fatalf("%s: states[2]=%s, want pending during drain; states=%v", stage, s.states[2], s.states)
				}
			}

			assertDrainedPending("after handleEvent")
			s.launchReady(ctx)
			assertDrainedPending("after launchReady during drain")
		})
	}
}

func TestDAGScanPrefixRebuildsFromZero(t *testing.T) {
	ctx := t.Context()
	s := scanScheduler(t, []TaskDef{{}, {}, {}})
	// Simulate a fresh scheduler on resume: pendingFrom starts at 0 and
	// completed prefix work is skipped without re-running before dispatching
	// the remaining pending tasks in input order.
	s.states[0] = TaskDone
	s.states[1] = TaskPending
	s.states[2] = TaskPending
	s.launchReady(ctx)
	if s.states[0] != TaskDone || s.states[1] != TaskInProgress {
		t.Fatalf("states=%v; resume must skip task 0 and dispatch task 1", s.states)
	}
	if s.pendingFrom != 2 {
		t.Fatalf("pendingFrom=%d; expected 2 after skipping task 0 and dispatching task 1", s.pendingFrom)
	}
	s.handleEvent(ctx, scanCompletion(t, s, 1))
	if s.states[2] != TaskInProgress || s.pendingFrom != 3 {
		t.Fatalf("after task 1: states=%v pendingFrom=%d; want task 2 in_progress and pendingFrom=3", s.states, s.pendingFrom)
	}
	s.handleEvent(ctx, scanCompletion(t, s, 2))
	if !slices.Equal(s.states, []TaskStatus{TaskDone, TaskDone, TaskDone}) || s.inProgress != 0 {
		t.Fatalf("final states=%v inProgress=%d", s.states, s.inProgress)
	}
}

func TestDAGScanRequeueTransitionFailure(t *testing.T) {
	ctx := t.Context()
	s := scanScheduler(t, []TaskDef{{}, {}, {}})
	s.launchReady(ctx)
	s.handleEvent(ctx, scanCompletion(t, s, 0))
	if s.states[0] != TaskDone || s.states[1] != TaskInProgress || s.pendingFrom != 2 {
		t.Fatalf("unexpected pre-reset state: states=%v pendingFrom=%d", s.states, s.pendingFrom)
	}
	// Wait for task 1's goroutine to finish before swapping the journal so no
	// worker concurrently writes to failingJournal.
	second := scanCompletion(t, s, 1)
	s.coord.SetEventJournal(failingJournal{err: errors.New("reset append failed")})
	if err := s.resetTask(ctx, 0, "retry"); err == nil {
		s.releaseInProgress(second)
		t.Fatal("resetTask should return an error on failing journal")
	}
	if s.states[0] != TaskDone || s.pendingFrom != 2 {
		s.releaseInProgress(second)
		t.Fatalf("failed reset mutated scheduler scan state: states=%v pendingFrom=%d", s.states, s.pendingFrom)
	}
	if got := s.coord.taskTracker.TodoList().Items()[0].Status; got != TaskDone {
		s.releaseInProgress(second)
		t.Fatalf("durable status=%s; failing transition leaked a new pending projection", got)
	}
	// Clear the failing journal and finish remaining tasks; task 0 must not
	// be re-dispatched or leak a slot.
	s.coord.SetEventJournal(nil)
	s.handleEvent(ctx, second)
	s.handleEvent(ctx, scanCompletion(t, s, 2))
	if !slices.Equal(s.states, []TaskStatus{TaskDone, TaskDone, TaskDone}) || s.inProgress != 0 {
		t.Fatalf("final states=%v inProgress=%d", s.states, s.inProgress)
	}
	if _, leaked := s.teamSlots[0]; leaked {
		t.Fatal("teamSlots[0] held after completion; reset leaked a duplicate admission")
	}
}

func TestDAGScanOrder(t *testing.T) {
	done := []TaskStatus{TaskDone, TaskDone, TaskDone}
	for _, tc := range []struct {
		name     string
		first    TaskDef
		failLast bool
		order    []int
		final    []TaskStatus
	}{
		{"input order", TaskDef{}, false, []int{0, 1, 2}, done},
		{"dependency", TaskDef{DependsOn: []int{2}}, false, []int{1, 2, 0}, done},
		{"failed predecessor", TaskDef{OrderAfter: []int{2}}, true, []int{1, 2, 0}, []TaskStatus{TaskDone, TaskDone, TaskError}},
		{"failed dependency", TaskDef{DependsOn: []int{2}}, true, []int{1, 2}, []TaskStatus{TaskBlocked, TaskDone, TaskError}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turns []scriptedTurn
			if tc.failLast {
				turns = []scriptedTurn{textTurn("done"), failTurn(errGenericWorkerFailure), textTurn("done")}
			}
			s := scanScheduler(t, []TaskDef{tc.first, {}, {}}, turns...)
			ctx := t.Context()
			s.sem <- struct{}{}
			s.launchReady(ctx)
			if s.inProgress != 0 || len(s.teamSlots) != 0 {
				t.Fatal("admitted while saturated")
			}
			<-s.sem
			s.launchReady(ctx)
			for _, idx := range tc.order {
				s.handleEvent(ctx, scanCompletion(t, s, idx))
			}
			s.markStranded()
			s.launchReady(ctx)
			if !slices.Equal(s.states, tc.final) || s.inProgress != 0 {
				t.Fatalf("final states %v, want %v; results: %v", s.states, tc.final, s.results)
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		s := scanScheduler(t, nil)
		s.launchReady(t.Context())
		if s.inProgress != 0 {
			t.Fatal("admitted work from empty batch")
		}
	})
	t.Run("resource released", func(t *testing.T) {
		claim := []ResourceClaim{{Resource: "vm", Mode: ResourceExclusive}}
		s := scanScheduler(t, []TaskDef{{Resources: claim}, {Resources: claim}, {}})
		ctx := t.Context()
		s.sem = make(chan struct{}, 2)
		s.sem <- struct{}{}
		s.launchReady(ctx)
		// Hold the first completion until the other permit has been used.
		first := scanCompletion(t, s, 0)
		<-s.sem
		s.launchReady(ctx)
		if s.teamSlots[2] == nil || s.states[1] != TaskPending {
			s.releaseInProgress(first)
			t.Fatalf("expected task 2 to bypass conflict: %v", s.states)
		}
		select {
		case second := <-s.eventCh:
			s.handleEvent(ctx, second)
		case <-time.After(30 * time.Second):
			s.releaseInProgress(first)
			t.Fatal("independent task did not complete")
		}
		s.handleEvent(ctx, first)
		s.handleEvent(ctx, scanCompletion(t, s, 1))
		if !slices.Equal(s.states, done) {
			t.Fatalf("final states %v", s.states)
		}
	})
}

func TestDAGScanSkipsOnlyModelTasksAfterReservationRefusal(t *testing.T) {
	provider := &recordingActionProvider{result: ActionResult{Outputs: map[string]any{"applied": true}}}
	c, session := newActionProviderCoordinator(t, provider, "scan-admission")
	c.reportStatus = func(StatusEvent) {}
	c.sessionData = NewSession()
	c.taskCache = newDefaultTaskCache(taskCacheDependencies{})
	c.maxConcurrent = 2
	c.sessionTime = time.Now()
	c.SetBudget(0, 160)
	// The first two holds cannot coexist. The smaller third one would fit
	// alongside either, so a simple continue would let it jump the queue.
	session.Agents["preparer"].Generation.MaxTokens = "100"
	session.Agents["auditor"].Generation.MaxTokens = "100"
	session.Agents["verifier"].Generation.MaxTokens = "20"
	worker := &gatedWorker{release: make(chan struct{})}
	c.workerAgentOverride = worker
	tasks := []TaskDef{
		{Agent: "preparer", Goal: "first"},
		{Agent: "auditor", Goal: "second"},
		{Agent: "verifier", Goal: "small"},
		structuredActionTask(),
	}
	specs := make([]TodoSpec, len(tasks))
	for i, task := range tasks {
		specs[i] = TodoSpec{Agent: task.Agent, Desc: task.Goal, Phase: task.Phase, Action: task.Action}
	}
	specs[3].PlanTaskID, specs[3].ContractID = "execute", "execute"
	items := c.taskTracker.TodoList().AddBatch(specs)
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	defer s.drainInProgress()
	release := sync.OnceFunc(func() { close(worker.release) })
	defer release()
	ctx := t.Context()
	s.launchReady(ctx)
	waitForStarted(t, worker, 1)
	if s.pendingFrom != 1 || !slices.Equal(s.states, []TaskStatus{TaskInProgress, TaskPending, TaskPending, TaskInProgress}) {
		t.Fatalf("before release: pendingFrom=%d states=%v", s.pendingFrom, s.states)
	}
	// Consume the action's completion to force a second scan with one
	// available slot and the first worker still holding its reservation.
	for done := range tasks {
		select {
		case res := <-s.eventCh:
			s.handleEvent(ctx, res)
			if res.err != nil {
				t.Fatalf("task %d: %v", res.idx, res.err)
			}
			if done == 0 {
				if res.idx != 3 || s.pendingFrom != 1 || items[1].Status != TaskPending || s.states[2] != TaskPending || c.Budget().Reserved() != 102 {
					t.Fatalf("after action: completion=%d pendingFrom=%d states=%v reserved=%d", res.idx, s.pendingFrom, s.states, c.Budget().Reserved())
				}
				release()
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("missing completion, states=%v", s.states)
		}
	}
	for i, item := range items {
		if item.Status != TaskDone {
			t.Fatalf("task %d status=%v", i, item.Status)
		}
	}
	if worker.started.Load() != 3 || provider.executed != 1 || s.inProgress != 0 || len(s.teamSlots) != 0 || len(s.sem) != 0 || len(s.dispatchHolds) != 0 || c.Budget().Reserved() != 0 {
		t.Fatalf("workers=%d actions=%d running=%d slots=%d permits=%d holds=%d reserved=%d", worker.started.Load(), provider.executed, s.inProgress, len(s.teamSlots), len(s.sem), len(s.dispatchHolds), c.Budget().Reserved())
	}
}
