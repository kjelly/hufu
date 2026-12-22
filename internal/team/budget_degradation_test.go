package team

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/execution"
)

func TestBudgetDegradationPausesLowPriorityAndProtectsRequiredReview(t *testing.T) {
	c := newTestCoordinator(t, withMaxRetries(0))
	c.session.Agents["worker"].Generation.MaxTokens = "100"
	c.maxConcurrent = 1
	c.SetBudget(0, 1000)
	c.SetWrapUpTokenReserve(400) // normal/low work ceiling = 600; review ceiling = 1000
	c.addTokens(600)             // right at wrap-up reserve boundary

	var ran []string
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		ran = append(ran, id)
		return textAgentResult("ok"), nil
	}})

	tasks := []TaskDef{
		{Agent: "worker", Goal: "optional check", Optional: true},
		{Agent: "worker", Goal: "diagnostic probe", Kind: TaskKindDiagnostic},
		{Agent: "worker", Goal: "sidecar note", Sidecar: true},
		{Agent: "worker", Goal: "normal work"},
		{Agent: "worker", Goal: "required review", Phase: PhaseVerify},
		{Agent: "worker", Goal: "required invariant gate", InvariantVerification: InvariantVerificationGate},
	}
	specs := make([]TodoSpec, len(tasks))
	for i, td := range tasks {
		specs[i] = TodoSpec{
			Agent: td.Agent, Desc: td.Goal, Optional: td.Optional, Kind: td.Kind,
			Phase: td.Phase, InvariantVerification: td.InvariantVerification,
		}
	}
	items := c.taskTracker.TodoList().AddBatch(specs)
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	t.Cleanup(s.drainInProgress)
	s.budgetDrain = true
	if _, err := s.run(t.Context()); err != nil {
		t.Fatalf("scheduler run failed: %v", err)
	}

	// Low-priority tasks must pause cleanly without running.
	for _, idx := range []int{0, 1, 2} {
		if s.states[idx] != TaskPaused {
			t.Errorf("task %d (%s) state = %s, want paused", idx, tasks[idx].Goal, s.states[idx])
		}
		if got := todoByID(t, c, items[idx].ID).Status; got != TaskPaused {
			t.Errorf("durable task %d status = %s, want paused", idx, got)
		}
	}
	// Normal task must remain pending under budget drain (not dispatched into wrap-up reserve).
	if s.states[3] != TaskPending {
		t.Errorf("normal task state = %s, want pending", s.states[3])
	}
	// Required review tasks must run using the wrap-up reserve.
	for _, idx := range []int{4, 5} {
		if s.states[idx] != TaskDone {
			t.Errorf("required review task %d (%s) state = %s, want done (err=%v)", idx, tasks[idx].Goal, s.states[idx], s.results[idx].err)
		}
	}
	if !c.workflowDispatchDraining() {
		t.Error("expected workflow dispatch drain to start after normal task hit wrap-up reserve")
	}
	wantRan := []string{items[4].ID, items[5].ID}
	if !slices.Equal(ran, wantRan) {
		t.Fatalf("executed task IDs = %v, want only required review %v", ran, wantRan)
	}
}

func TestBudgetDegradationNormalStepCannotEnterWrapUpReserve(t *testing.T) {
	c := newTestCoordinator(t)
	c.SetBudget(0, 1000)
	c.SetWrapUpTokenReserve(400) // normal/low ceiling = 600, review ceiling = 1000
	c.addTokens(500)

	normalHold, err := c.tokenBudgetRoot().reserveDispatchForPriority(50, dispatchPriorityNormal)
	if err != nil {
		t.Fatalf("expected normal dispatch hold to fit before reserve: %v", err)
	}
	normalCtx := withDispatchAdmission(t.Context(), &dispatchAdmission{hold: normalHold, priority: dispatchPriorityNormal})
	if _, err := c.reserveTokenStepFor(normalCtx, 150); !isBudgetAdmissionError(err) {
		t.Fatalf("normal step into wrap-up reserve = %v, want budgetAdmissionError", err)
	}

	reviewHold, err := c.tokenBudgetRoot().reserveDispatchForPriority(100, dispatchPriorityReview)
	if err != nil {
		t.Fatalf("expected review dispatch hold to fit in wrap-up reserve: %v", err)
	}
	reviewCtx := withDispatchAdmission(t.Context(), &dispatchAdmission{hold: reviewHold, priority: dispatchPriorityReview})
	step, err := c.reserveTokenStepFor(reviewCtx, 200)
	if err != nil {
		t.Fatalf("expected review step inside wrap-up reserve to succeed: %v", err)
	}
	c.releaseTokenStep(&step)
}

func TestBudgetDegradationResendKeepsDispatchPriority(t *testing.T) {
	c := newTestCoordinator(t)
	c.SetBudget(0, 10000)
	c.SetWrapUpTokenReserve(2000) // normal work ceiling = 8000; review ceiling = 10000
	c.addTokens(6000)

	hold, err := c.tokenBudgetRoot().reserveDispatchForPriority(1500, dispatchPriorityNormal)
	if err != nil {
		t.Fatalf("reserve normal dispatch in work budget: %v", err)
	}
	ctx := withDispatchAdmission(t.Context(), &dispatchAdmission{hold: hold, priority: dispatchPriorityNormal})
	reservation, err := c.reserveTokenStepFor(ctx, 1500)
	if err != nil {
		t.Fatalf("admit normal step in work budget: %v", err)
	}
	step := &tokenStepAdmission{reservation: reservation, estimate: 1500}
	ctx = context.WithValue(ctx, tokenStepKey{}, step)
	if err := step.beginInvocation(ctx, c, "first"); err != nil {
		t.Fatalf("begin first invocation: %v", err)
	}
	step.settleInvocation(ctx, c, "first", agent.ProviderInvocationResult{Outcome: agent.ProviderInvocationProviderError})
	if c.TokensUsed() != 7500 {
		t.Fatalf("usage after 429 estimate = %d, want 7500", c.TokensUsed())
	}

	// The resend must stay normal-priority: 7500 used + 1500 requested exceeds
	// the 8000 work ceiling and cannot borrow the required-review reserve.
	err = step.beginInvocation(ctx, c, "second")
	if !isBudgetAdmissionError(err) {
		t.Fatalf("resend admission error = %v, want budgetAdmissionError", err)
	}
	budgetErr, ok := err.(budgetAdmissionError)
	if !ok || !budgetErr.reviewReserve {
		t.Fatalf("resend admission = %+v, want normal-priority refusal with the review reserve intact", budgetErr)
	}
}

func TestBudgetDegradationLargeNonReviewDispatchStillRunsRequiredReview(t *testing.T) {
	for _, tc := range []struct {
		name      string
		blocked   TaskDef
		wantState TaskStatus
		wantDrain bool
	}{
		{
			name:      "normal",
			blocked:   TaskDef{Agent: "worker", Goal: "large normal work"},
			wantState: TaskPending,
			wantDrain: true,
		},
		{
			name:      "low priority",
			blocked:   TaskDef{Agent: "worker", Goal: "large optional work", Optional: true},
			wantState: TaskPaused,
			wantDrain: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t, withMaxRetries(0))
			c.session.Agents["worker"].Generation.MaxTokens = "3000"
			reviewer := *c.session.Agents["worker"]
			reviewer.Name = "reviewer"
			reviewer.Generation.MaxTokens = "1000"
			c.session.Agents["reviewer"] = &reviewer
			c.maxConcurrent = 1
			c.SetBudget(0, 10000)
			c.SetWrapUpTokenReserve(2000) // normal work ceiling = 8000; review ceiling = 10000
			c.addTokens(8000)

			var ran []string
			c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				id, _ := ctx.Value(todoIDKey{}).(string)
				ran = append(ran, id)
				return textAgentResult("ok"), nil
			}})

			tasks := []TaskDef{
				tc.blocked,
				{Agent: "reviewer", Goal: "required review", Phase: PhaseVerify},
			}
			items := c.taskTracker.TodoList().AddBatch([]TodoSpec{
				{Agent: "worker", Desc: tc.blocked.Goal, Optional: tc.blocked.Optional},
				{Agent: "reviewer", Desc: "required review", Phase: PhaseVerify},
			})
			s := mustNewDAGScheduler(t, c, tasks, items, nil)
			t.Cleanup(s.drainInProgress)
			s.budgetDrain = true
			if _, err := s.run(t.Context()); err != nil {
				t.Fatalf("scheduler run failed: %v", err)
			}

			// The non-review hold exceeds the remaining total and the work
			// ceiling, so it is refused. Its refusal must not drain before the
			// ready required review consumes the reserve: the review has its
			// own smaller dispatch estimate.
			if s.states[0] != tc.wantState {
				t.Errorf("blocked task state = %s, want %s", s.states[0], tc.wantState)
			}
			if s.states[1] != TaskDone {
				t.Errorf("required review state = %s, want done (err=%v)", s.states[1], s.results[1].err)
			}
			if !slices.Equal(ran, []string{items[1].ID}) {
				t.Errorf("executed task IDs = %v, want only required review %v", ran, items[1].ID)
			}
			if got := c.workflowDispatchDraining(); got != tc.wantDrain {
				t.Errorf("workflow dispatch draining = %t, want %t", got, tc.wantDrain)
			}
		})
	}
}

// A paused low-priority occurrence is resumable budget degradation, not a
// failed task. ExecuteTasks must keep that outcome in the batch summary and
// must not turn a pause-only batch into errAllWorkerTasksFailed.
func TestBudgetDegradationPausedOutcomeSurvivesBatchReporting(t *testing.T) {
	for _, tc := range []struct {
		name          string
		includeReview bool
		wantCompleted int
	}{
		{name: "paused only", wantCompleted: 0},
		{name: "paused beside completed review", includeReview: true, wantCompleted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t, withMaxRetries(0))
			c.delegatedTasks = make(map[string]int)
			c.session.Config.AllowFreeTextResults = true
			c.session.Agents["worker"].SideEffect = string(SideEffectNone)
			c.session.Agents["worker"].Generation.MaxTokens = "3000"
			registry := NewExecutionRegistry()
			if err := registry.Register(fakeLanguageModelBackend{fakeExecutionBackend{name: "ollama", kind: execution.BackendKindLLM}}); err != nil {
				t.Fatal(err)
			}
			c.SetExecutionRegistry(registry)
			reviewer := *c.session.Agents["worker"]
			reviewer.Name = "reviewer"
			reviewer.Generation.MaxTokens = "1000"
			c.session.Agents["reviewer"] = &reviewer
			c.maxConcurrent = 1
			c.SetBudget(0, 10000)
			c.SetWrapUpTokenReserve(2000) // work ceiling 8000; review ceiling 10000
			c.addTokens(8000)             // the critic's hold exceeds the work ceiling
			var ran atomic.Int32
			c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				ran.Add(1)
				return textAgentResult("reviewed"), nil
			}})

			tasks := []TaskDef{{Agent: "worker", Goal: "optional critic", Phase: PhaseVerify, Optional: true}}
			if tc.includeReview {
				tasks = append(tasks, TaskDef{Agent: "reviewer", Goal: "required review", Phase: PhaseVerify})
			}
			message, err := c.ExecuteTasks(t.Context(), tasks)
			if err != nil {
				t.Fatalf("ExecuteTasks = %q, %v; want the pause reported without a batch failure", message, err)
			}
			if got := int(ran.Load()); got != tc.wantCompleted {
				t.Fatalf("provider calls = %d, want %d", got, tc.wantCompleted)
			}
			if strings.Contains(message, "failed") || strings.Contains(message, "ERROR") {
				t.Fatalf("paused work reported as a failure: %q", message)
			}
			if !strings.Contains(message, "PAUSED (resumable)") || !strings.Contains(message, "1 paused for resume") {
				t.Fatalf("batch summary lost the paused outcome: %q", message)
			}
			items := c.taskTracker.TodoList().Items()
			paused, done := 0, 0
			for _, item := range items {
				switch item.Status {
				case TaskPaused:
					paused++
				case TaskDone:
					done++
				}
			}
			if paused != 1 || done != tc.wantCompleted {
				t.Fatalf("durable statuses paused=%d done=%d, want paused=1 done=%d", paused, done, tc.wantCompleted)
			}
		})
	}
}

// A model step refused after dispatch without a phase workflow returns its
// occurrence to pending: the worker made no provider call and the ledger
// rejects the same estimate on every retry, so the batch must report resumable
// pending work instead of turning it into errAllWorkerTasksFailed.
func TestBudgetDegradationPendingStepRefusalSurvivesBatchReporting(t *testing.T) {
	for _, tc := range []struct {
		name          string
		includeReview bool
		wantCompleted int
	}{
		{name: "pending only", wantCompleted: 0},
		{name: "pending beside completed review", includeReview: true, wantCompleted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t, withMaxRetries(0))
			c.delegatedTasks = make(map[string]int)
			c.session.Config.AllowFreeTextResults = true
			c.session.Agents["worker"].SideEffect = string(SideEffectNone)
			c.session.Agents["worker"].Generation.MaxTokens = "3000"
			c.session.Config.Reliability.MaxTokensPerAttempt = 1000
			c.session.Config.Reliability.MaxTokensPerAttemptSet = true
			registry := NewExecutionRegistry()
			if err := registry.Register(fakeLanguageModelBackend{fakeExecutionBackend{name: "ollama", kind: execution.BackendKindLLM}}); err != nil {
				t.Fatal(err)
			}
			c.SetExecutionRegistry(registry)
			reviewer := *c.session.Agents["worker"]
			reviewer.Name = "reviewer"
			reviewer.Generation.MaxTokens = "1000"
			c.session.Agents["reviewer"] = &reviewer
			c.maxConcurrent = 1
			c.SetBudget(0, 10000)
			c.SetWrapUpTokenReserve(2000) // work ceiling 8000; review ceiling 10000
			c.addTokens(6950)             // the critic's hold fits; its step does not
			var calls atomic.Int32
			c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				if calls.Add(1) == 1 {
					if _, _, err := call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{Messages: call.Messages}); err != nil {
						return nil, err
					}
					return nil, errors.New("critic step was admitted; the fixture needs a step refusal")
				}
				return textAgentResult("reviewed"), nil
			}})

			tasks := []TaskDef{{Agent: "worker", Goal: "optional critic", Phase: PhaseVerify, Optional: true}}
			if tc.includeReview {
				tasks = append(tasks, TaskDef{Agent: "reviewer", Goal: "required review", Phase: PhaseVerify})
			}
			message, err := c.ExecuteTasks(t.Context(), tasks)
			if err != nil {
				t.Fatalf("ExecuteTasks = %q, %v; want the pending step refusal reported without a batch failure", message, err)
			}
			if got := int(calls.Load()); got != tc.wantCompleted+1 {
				t.Fatalf("provider calls = %d, want %d", got, tc.wantCompleted+1)
			}
			if strings.Contains(message, "failed") || strings.Contains(message, "ERROR") {
				t.Fatalf("pending work reported as a failure: %q", message)
			}
			if !strings.Contains(message, "PENDING (resumable)") || !strings.Contains(message, "1 pending for resume") {
				t.Fatalf("batch summary lost the pending outcome: %q", message)
			}
			pending, done := 0, 0
			for _, item := range c.taskTracker.TodoList().Items() {
				switch item.Status {
				case TaskPending:
					pending++
				case TaskDone:
					done++
				}
			}
			if pending != 1 || done != tc.wantCompleted {
				t.Fatalf("durable statuses pending=%d done=%d, want pending=1 done=%d", pending, done, tc.wantCompleted)
			}
		})
	}
}

// A successor ordered after a budget-paused producer must stay pending for
// resume. Blocking it would report a failure beside the pause and would make
// the resumed run skip it as a terminal task.
func TestBudgetDegradationPausedProducerKeepsOrderedSuccessorResumable(t *testing.T) {
	c := newTestCoordinator(t, withMaxRetries(0))
	c.initEventStore()
	c.delegatedTasks = make(map[string]int)
	c.session.Config.AllowFreeTextResults = true
	c.session.Agents["worker"].SideEffect = string(SideEffectNone)
	c.session.Agents["worker"].Generation.MaxTokens = "3000"
	registry := NewExecutionRegistry()
	if err := registry.Register(fakeLanguageModelBackend{fakeExecutionBackend{name: "ollama", kind: execution.BackendKindLLM}}); err != nil {
		t.Fatal(err)
	}
	c.SetExecutionRegistry(registry)
	reviewer := *c.session.Agents["worker"]
	reviewer.Name = "reviewer"
	reviewer.Generation.MaxTokens = "1000"
	c.session.Agents["reviewer"] = &reviewer
	c.maxConcurrent = 1
	c.SetBudget(0, 10000)
	c.SetWrapUpTokenReserve(2000) // work ceiling 8000; review ceiling 10000
	c.addTokens(8000)             // the critic's dispatch hold exceeds the work ceiling
	var ran []string
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		ran = append(ran, id)
		return textAgentResult("reviewed"), nil
	}})
	tasks := []TaskDef{
		{Agent: "worker", Goal: "first critic", Phase: PhaseVerify, Optional: true},
		{Agent: "worker", Goal: "second critic", Phase: PhaseVerify, Optional: true, OrderAfter: []int{0}},
		{Agent: "reviewer", Goal: "required review", Phase: PhaseVerify},
	}
	message, err := c.ExecuteTasks(t.Context(), tasks)
	if err != nil {
		t.Fatalf("ExecuteTasks = %q, %v; want the ordered wait reported as resumable", message, err)
	}
	if strings.Contains(message, "failed") || strings.Contains(message, "ERROR") {
		t.Fatalf("ordered wait reported as a failure: %q", message)
	}
	if !strings.Contains(message, "1 paused for resume") || !strings.Contains(message, "1 pending for resume") {
		t.Fatalf("batch summary lost the resumable outcomes: %q", message)
	}
	items := make(map[string]*TodoItem, len(tasks))
	for _, item := range c.taskTracker.TodoList().Items() {
		items[item.Goal] = item
	}
	first, successor, review := items["first critic"], items["second critic"], items["required review"]
	if first == nil || successor == nil || review == nil {
		t.Fatalf("tracked tasks = %+v, want all three occurrences", items)
	}
	if first.Status != TaskPaused {
		t.Fatalf("first critic status = %s, want paused", first.Status)
	}
	if successor.Status != TaskPending || successor.FailureEvent != nil || successor.Detail != "" {
		t.Fatalf("ordered successor status=%s failure=%+v detail=%q; want pending for resume", successor.Status, successor.FailureEvent, successor.Detail)
	}
	if review.Status != TaskDone {
		t.Fatalf("required review status = %s, want done", review.Status)
	}
	if !slices.Equal(ran, []string{review.ID}) {
		t.Fatalf("executed task IDs = %v, want only the independent required review %s", ran, review.ID)
	}

	// A resumed run with replenished budget drives the paused critic and then
	// its ordered successor without replaying the completed review.
	c.wrapUp.Store(0)
	c.SetBudget(0, 100000)
	count, err := c.ResumeInterruptedTasks(t.Context())
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if count != 2 {
		t.Fatalf("resumed occurrences = %d, want 2 (%v)", count, ran)
	}
	if !slices.Equal(ran, []string{review.ID, first.ID, successor.ID}) {
		t.Fatalf("provider calls = %v, want review then both ordered critics", ran)
	}
	for _, item := range []*TodoItem{first, successor} {
		if got := todoByID(t, c, item.ID); got.Status != TaskDone {
			t.Fatalf("resumed task %s status = %s, want done", item.ID, got.Status)
		}
	}
}

// A leaf paused at dispatch during resume made no provider call: it is not a
// re-driven occurrence and its refusal must not become the resume error.
func TestBudgetDegradationResumedPausedLeafIsNotReportedAsDriven(t *testing.T) {
	c := newTestCoordinator(t, withMaxRetries(0))
	c.session.Agents["worker"].Generation.MaxTokens = "1000"
	c.SetBudget(0, 1000)
	c.SetWrapUpTokenReserve(400) // work ceiling 600
	c.addTokens(600)             // the leaf's dispatch hold cannot fit
	var calls atomic.Int32
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		calls.Add(1)
		return textAgentResult("ok"), nil
	}})
	tasks := []TaskDef{{Agent: "worker", Goal: "optional leaf", Phase: PhaseVerify, Optional: true}}
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "optional leaf", Phase: PhaseVerify, Optional: true}})
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	t.Cleanup(s.drainInProgress)

	count, err := c.runResumedWorksetScheduler(t.Context(), s)
	if err != nil || count != 0 || calls.Load() != 0 {
		t.Fatalf("resumed paused leaf count=%d err=%v calls=%d; want it neither driven nor failed", count, err, calls.Load())
	}
	if s.states[0] != TaskPaused || s.results[0].resumeStatus != TaskPaused {
		t.Fatalf("paused leaf state=%s recorded=%q, want paused", s.states[0], s.results[0].resumeStatus)
	}
	if got := todoByID(t, c, items[0].ID).Status; got != TaskPaused {
		t.Fatalf("durable leaf status = %s, want paused", got)
	}
}

func TestBudgetDegradationExhaustedNeverSkipsRequiredReview(t *testing.T) {
	c := newTestCoordinator(t, withMaxRetries(0))
	c.initEventStore()
	c.maxConcurrent = 1
	c.SetBudget(0, 100)
	c.SetWrapUpTokenReserve(40)
	c.addTokens(100) // completely exhausted

	var calls atomic.Int32
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(_ context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		calls.Add(1)
		return textAgentResult("should not run"), nil
	}})

	tasks := []TaskDef{
		{Agent: "worker", Goal: "normal task"},
		{Agent: "worker", Goal: "required review", Phase: PhaseVerify},
	}
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "worker", Desc: "normal task"},
		{Agent: "worker", Desc: "required review", Phase: PhaseVerify},
	})
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	if _, err := s.run(t.Context()); err != nil {
		t.Fatalf("scheduler run err = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("exhausted budget invoked model %d times, want 0", calls.Load())
	}
	for i, state := range s.states {
		if state != TaskError {
			t.Errorf("task %d state = %s, want error (never skipped)", i, state)
		}
		if !isBudgetAdmissionError(s.results[i].err) {
			t.Errorf("task %d err = %v, want budgetAdmissionError", i, s.results[i].err)
		}
	}
}

func TestBudgetDegradationPendingFromResumeAndRetrySettlement(t *testing.T) {
	c := newTestCoordinator(t, withMaxRetries(0))
	c.session.Agents["worker"].Generation.MaxTokens = "100"
	c.maxConcurrent = 1
	c.SetBudget(0, 1000)
	c.SetWrapUpTokenReserve(400) // normal/low ceiling = 600; review ceiling = 1000

	var effects atomic.Int32
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		if id == "1" {
			effects.Add(1)
			// Simulate consuming up to the wrap-up boundary while running task 0.
			c.addTokens(600)
		}
		return textAgentResult("done-" + id), nil
	}})

	tasks := []TaskDef{
		{Agent: "worker", Goal: "accepted side effect"},
		{Agent: "worker", Goal: "optional task", Optional: true},
		{Agent: "worker", Goal: "deferred normal task"},
		{Agent: "worker", Goal: "required review", Phase: PhaseVerify},
	}
	specs := make([]TodoSpec, len(tasks))
	for i, td := range tasks {
		specs[i] = TodoSpec{Agent: td.Agent, Desc: td.Goal, Optional: td.Optional, Phase: td.Phase}
	}
	items := c.taskTracker.TodoList().AddBatch(specs)

	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	t.Cleanup(s.drainInProgress)
	s.budgetDrain = true
	s.launchReady(t.Context())
	first := scanCompletion(t, s, 0)
	s.handleEvent(t.Context(), first)

	// Task 0 done (pendingFrom passed 0); task 1 paused; task 2 remains pending pinning pendingFrom at 2; task 3 runs with wrap-up reserve.
	if s.states[0] != TaskDone || s.states[1] != TaskPaused || s.states[2] != TaskPending || s.states[3] != TaskInProgress {
		t.Fatalf("states after first wave = %v, want [done paused pending in_progress] (first err=%v)", s.states, first.err)
	}
	if s.pendingFrom != 2 {
		t.Fatalf("pendingFrom = %d, want 2 (pinned at deferred normal task)", s.pendingFrom)
	}
	if slices.Contains(s.states[:s.pendingFrom], TaskPending) {
		t.Fatalf("pendingFrom=%d skipped a pending task in %v", s.pendingFrom, s.states)
	}
	s.handleEvent(t.Context(), scanCompletion(t, s, 3))
	if s.states[3] != TaskDone {
		t.Fatalf("review task state = %s, want done", s.states[3])
	}

	// Simulate resume with replenished budget: pendingFrom rebuilds from 0,
	// already-accepted task 0 is NOT replayed, and task 2 executes cleanly.
	c.wrapUp.Store(0)
	c.SetBudget(0, 2000)
	acceptedReceipt := todoByID(t, c, items[0].ID).ExecutionReceipt
	resumed := mustNewDAGScheduler(t, c, tasks, items, nil)
	t.Cleanup(resumed.drainInProgress)
	resumed.states[0] = TaskDone
	resumed.states[1] = TaskPaused
	resumed.states[2] = TaskPending
	resumed.states[3] = TaskDone
	resumed.launchReady(t.Context())
	if resumed.pendingFrom != 4 || resumed.states[2] != TaskInProgress {
		t.Fatalf("resumed pendingFrom=%d states=%v, want pendingFrom=4 and task 2 in_progress", resumed.pendingFrom, resumed.states)
	}
	resumed.handleEvent(t.Context(), scanCompletion(t, resumed, 2))
	if resumed.states[2] != TaskDone {
		t.Fatalf("resumed task 2 state = %s, want done", resumed.states[2])
	}
	if effects.Load() != 1 {
		t.Fatalf("accepted side effects = %d, want 1 (must not replay on resume)", effects.Load())
	}
	if got := todoByID(t, c, items[0].ID).ExecutionReceipt; !sameCanonicalEvidence(got, acceptedReceipt) {
		t.Fatalf("accepted receipt changed across resume")
	}

	// Reconcile retry token settlement across restart without double charging.
	c.initEventStore()
	req := agent.ProviderRequest{ModelID: "ollama/gpt", InvocationID: "retry-settle-1", AdmissionContext: providerAdmissionTestContext(t, "ollama/gpt")}
	r, err := c.reserveTokenStep(50)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), tokenStepKey{}, &tokenStepAdmission{reservation: r, estimate: 50})
	adm := providerRequestAdmission{c: c}
	if err := adm.CommitProviderInvocation(ctx, req); err != nil {
		t.Fatal(err)
	}
	result := agent.ProviderInvocationResult{Outcome: agent.ProviderInvocationSuccess, Usage: &agent.ProviderInvocationUsage{TotalTokens: 30}}
	adm.SettleProviderInvocation(ctx, req, result)
	usedAfterFirst := c.TokensUsed()
	adm.SettleProviderInvocation(ctx, req, result)
	if c.TokensUsed() != usedAfterFirst {
		t.Fatalf("duplicate settlement changed TokensUsed: %d -> %d", usedAfterFirst, c.TokensUsed())
	}
	events := mustReadEvents(t, c.eventStore)
	if err := c.restoreProviderTokens(events); err != nil {
		t.Fatal(err)
	}
	if c.TokensUsed() != usedAfterFirst {
		t.Fatalf("replay changed TokensUsed: %d -> %d", usedAfterFirst, c.TokensUsed())
	}
}

func TestBudgetDegradationInProgressRefusalStillRunsRequiredReview(t *testing.T) {
	c := newTestCoordinator(t, withMaxRetries(0))
	c.session.Agents["worker"].Generation.MaxTokens = "100"
	c.maxConcurrent = 1
	c.SetBudget(0, 1000)
	c.SetWrapUpTokenReserve(400) // normal work ceiling = 600; review ceiling = 1000
	c.addTokens(600)

	var ran []string
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		ran = append(ran, id)
		return textAgentResult("ok"), nil
	}})

	tasks := []TaskDef{
		{Agent: "worker", Goal: "normal work"},
		{Agent: "worker", Goal: "required review", Phase: PhaseVerify},
	}
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "worker", Desc: "normal work"},
		{Agent: "worker", Desc: "required review", Phase: PhaseVerify},
	})
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	t.Cleanup(s.drainInProgress)
	s.budgetDrain = true

	// The normal task was admitted before the run reached the wrap-up
	// boundary; its next step is refused. The pending required review must
	// still consume the reserve instead of being stranded behind the drain.
	s.states[0] = TaskInProgress
	s.inProgress = 1
	s.handleEvent(t.Context(), agentTaskResult{
		agentName: tasks[0].Agent,
		todoID:    items[0].ID,
		task:      tasks[0].Goal,
		err:       budgetAdmissionError{reason: "step admission hit the wrap-up boundary", reviewReserve: true},
		idx:       0,
	})

	if s.states[0] != TaskPending {
		t.Fatalf("normal task state = %s, want pending", s.states[0])
	}
	if s.states[1] != TaskInProgress {
		t.Fatalf("required review state = %s, want in_progress (err=%v)", s.states[1], s.results[1].err)
	}
	s.handleEvent(t.Context(), scanCompletion(t, s, 1))
	if s.states[1] != TaskDone {
		t.Fatalf("required review state = %s, want done (err=%v)", s.states[1], s.results[1].err)
	}
	if !slices.Equal(ran, []string{items[1].ID}) {
		t.Fatalf("executed task IDs = %v, want only required review %v", ran, items[1].ID)
	}
	if !c.workflowDispatchDraining() {
		t.Fatal("expected dispatch drain after the required review finished")
	}
}

func TestBudgetDegradationInProgressLowPriorityRefusalStillRunsRequiredReview(t *testing.T) {
	c := newTestCoordinator(t, withMaxRetries(0))
	c.session.Agents["worker"].Generation.MaxTokens = "100"
	c.maxConcurrent = 1
	c.SetBudget(0, 1000)
	c.SetWrapUpTokenReserve(400) // work ceiling = 600; review ceiling = 1000
	c.addTokens(600)

	var ran []string
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		ran = append(ran, id)
		return textAgentResult("ok"), nil
	}})

	tasks := []TaskDef{
		{Agent: "worker", Goal: "optional check", Optional: true},
		{Agent: "worker", Goal: "required review", Phase: PhaseVerify},
	}
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "worker", Desc: "optional check", Optional: true},
		{Agent: "worker", Desc: "required review", Phase: PhaseVerify},
	})
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	t.Cleanup(s.drainInProgress)
	s.budgetDrain = true

	// A low-priority task admitted before the boundary can refuse its next
	// step while already in progress. Because it may have produced side
	// effects it is restored to pending for resume, but its refusal must not
	// start a drain that strands the pending required review.
	s.states[0] = TaskInProgress
	s.inProgress = 1
	s.handleEvent(t.Context(), agentTaskResult{
		agentName: tasks[0].Agent,
		todoID:    items[0].ID,
		task:      tasks[0].Goal,
		err: budgetAdmissionError{
			reason:           "low-priority step admission hit the wrap-up boundary",
			reviewReserve:    true,
			pauseLowPriority: true,
			hardBoundary:     true,
		},
		idx: 0,
	})

	if s.states[0] != TaskPending {
		t.Fatalf("low-priority task state = %s, want pending", s.states[0])
	}
	if s.states[1] != TaskInProgress {
		t.Fatalf("required review state = %s, want in_progress (err=%v)", s.states[1], s.results[1].err)
	}
	s.handleEvent(t.Context(), scanCompletion(t, s, 1))
	if s.states[1] != TaskDone {
		t.Fatalf("required review state = %s, want done (err=%v)", s.states[1], s.results[1].err)
	}
	if !slices.Equal(ran, []string{items[1].ID}) {
		t.Fatalf("executed task IDs = %v, want only required review %v", ran, items[1].ID)
	}
	if !c.workflowDispatchDraining() {
		t.Fatal("expected dispatch drain after the required review finished")
	}
}
