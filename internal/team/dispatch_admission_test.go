package team

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/tools"
)

func TestBudgetLedgerDispatchReservation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		limit     int64
		used      int64
		reserved  int64
		amount    int64
		wantAdmit bool
		wantHeld  int64
	}{
		{name: "no token limit is a no-op", amount: 500, wantAdmit: true},
		{name: "fits the remaining budget", limit: 100, used: 20, reserved: 30, amount: 40, wantAdmit: true, wantHeld: 70},
		{name: "exact fill is refused so the run is not exhausted by its own hold", limit: 100, used: 20, reserved: 30, amount: 50, wantHeld: 30},
		{name: "over the remaining budget is refused without a partial charge", limit: 100, used: 60, reserved: 30, amount: 20, wantHeld: 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var l budgetLedger
			l.setLimits(0, tt.limit)
			l.addTokens(tt.used)
			if tt.reserved > 0 {
				if _, err := l.reserve(tt.reserved); err != nil {
					t.Fatalf("seed reservation: %v", err)
				}
			}
			_, err := l.reserveDispatch(tt.amount)
			if (err == nil) != tt.wantAdmit {
				t.Fatalf("reserveDispatch error = %v, want admit=%v", err, tt.wantAdmit)
			}
			if got := l.Reserved(); got != tt.wantHeld {
				t.Fatalf("Reserved() = %d, want %d", got, tt.wantHeld)
			}
			if got := l.TokensUsed(); got != tt.used {
				t.Fatalf("TokensUsed() = %d, want untouched %d", got, tt.used)
			}
		})
	}
}

func TestBudgetLedgerDispatchReservationIsAtomicUnderContention(t *testing.T) {
	t.Parallel()
	var l budgetLedger
	// Each hold is 30; 100 tokens leave room for three (3*30 < 100, 4*30 >= 100).
	l.setLimits(0, 100)
	const workers = 8
	var admitted atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := l.reserveDispatch(30); err == nil {
				admitted.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := admitted.Load(); got != 3 {
		t.Fatalf("admitted %d dispatches, want 3", got)
	}
	if got := l.Reserved(); got != 90 {
		t.Fatalf("Reserved() = %d, want 90", got)
	}
}

func TestDispatchHoldHandsOffToFirstStepAndKeepsUsage(t *testing.T) {
	t.Parallel()
	c := &Coordinator{}
	c.SetBudget(0, 100)
	c.budgetLedger.addTokens(10)
	td := TaskDef{Agent: "worker"}
	admission := c.admitDispatch(td, strings.Repeat("x", 40)) // 10 tokens
	if admission.refusal != nil {
		t.Fatalf("dispatch refused: %v", admission.refusal)
	}
	held := c.Budget().Reserved()
	ctx := withDispatchAdmission(context.Background(), admission)

	// Step admission counts usage, not the dispatch hold, and still refuses a
	// step past the remaining budget: 10+95 > 100.
	if _, err := c.reserveTokenStep(95); err == nil {
		t.Fatal("control: a step past the remaining budget unexpectedly fit")
	}
	step, err := c.reserveTokenStepFor(ctx, 85)
	if err != nil {
		t.Fatalf("first step did not take over the dispatch hold: %v", err)
	}
	if got := c.Budget().Reserved(); got != 85 {
		t.Fatalf("Reserved() = %d after hand-off, want 85 (hold %d released)", got, held)
	}
	// A refused later step keeps the earlier accounting; nothing is half charged.
	if _, err := c.reserveTokenStepFor(ctx, 85); err == nil {
		t.Fatal("second step stacked past the budget")
	}
	if got := c.Budget().Reserved(); got != 85 {
		t.Fatalf("Reserved() = %d after refused step, want 85", got)
	}
	c.commitTokenStep(&step, 25)
	c.releaseDispatch(admission) // already handed off: must be a no-op
	if got, want := c.Budget().Reserved(), int64(0); got != want {
		t.Fatalf("Reserved() = %d, want %d", got, want)
	}
	if got := c.TokensUsed(); got != 35 {
		t.Fatalf("TokensUsed() = %d, want 35", got)
	}
}

func TestDispatchHoldReleaseNeverErasesUsage(t *testing.T) {
	t.Parallel()
	c := &Coordinator{}
	c.SetBudget(0, 1000)
	c.budgetLedger.addTokens(40)
	admission := c.admitDispatch(TaskDef{Agent: "worker"}, "some task text")
	if got := c.Budget().Reserved(); got == 0 {
		t.Fatal("dispatch reserved nothing")
	}
	c.releaseDispatch(admission)
	c.releaseDispatch(admission)
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after release, want 0", got)
	}
	if got := c.TokensUsed(); got != 40 {
		t.Fatalf("TokensUsed() = %d, want 40 preserved", got)
	}
}

func TestAdmittedDispatchIsNotRefusedBySiblingTokenReservation(t *testing.T) {
	t.Parallel()
	c := &Coordinator{}
	c.SetBudget(0, 100)
	var admissions []*dispatchAdmission
	for range 2 {
		admission := c.admitDispatch(TaskDef{Agent: "worker"}, strings.Repeat("x", 40)) // 10
		if admission.refusal != nil {
			t.Fatalf("dispatch refused: %v", admission.refusal)
		}
		admissions = append(admissions, admission)
	}
	// A sibling's first step fills the ledger while both dispatch holds remain.
	if _, err := c.reserveTokenStep(80); err != nil {
		t.Fatalf("sibling step reservation: %v", err)
	}
	if exceeded, _ := c.Budget().Exceeded(0); !exceeded {
		t.Fatal("control: the ledger is not at the exhausted threshold")
	}
	ctx := withDispatchAdmission(context.Background(), admissions[1])
	if err := dispatchAdmissionErrorFor(ctx, c); err != nil {
		t.Fatalf("admitted dispatch refused by a sibling's step reservation: %v", err)
	}
	// The start-time check counts admitted steps, not the provisional holds, so
	// a task that needs no model step of its own is not refused by them.
	if err := dispatchAdmissionErrorFor(context.Background(), c); err != nil {
		t.Fatalf("start-time check refused a task that needs no model step: %v", err)
	}
	if _, err := c.reserveTokenStep(21); err == nil {
		t.Fatal("control: a model step was admitted past the step share's limit")
	}
	c.budgetLedger.setLimits(1, 0)
	err := dispatchAdmissionErrorFor(ctx, c)
	budget, ok := err.(budgetAdmissionError)
	if !ok || !budget.wallClock {
		t.Fatalf("an admitted dispatch must still observe the wall-clock budget, got %v", err)
	}
}

func TestNativeActionDispatchSkipsModelBudgetHold(t *testing.T) {
	t.Parallel()
	c := &Coordinator{session: &TeamSession{Config: agent.TeamConfig{
		Generation: agent.GenerationParams{MaxTokens: "4096"},
	}}}
	c.SetBudget(0, 4096)
	c.budgetLedger.addTokens(3596) // 500 left: below a 4096-output model hold.
	action := TaskDef{Agent: "worker", Goal: "verify", Action: &Action{Capability: "structured-actions", Type: "verify"}}
	admission := c.admitDispatch(action, action.Goal)
	if admission != nil {
		t.Fatalf("native action admission = %#v, want no model-output hold", admission)
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after admitting a native action, want 0", got)
	}
	// The ordinary start-time check still admits the action because the run is
	// below its limit, matching the pre-reservation behavior.
	if err := dispatchAdmissionErrorFor(t.Context(), c); err != nil {
		t.Fatalf("low-budget native action was refused: %v", err)
	}
	// Control: a model worker with the same remaining budget is refused because
	// its 4096-token output estimate does not fit.
	worker := c.admitDispatch(TaskDef{Agent: "worker", Goal: "task"}, "task")
	if worker == nil || worker.refusal == nil {
		t.Fatalf("model worker admission = %#v, want a budget refusal", worker)
	}
	// A native action still observes genuine exhaustion through the existing
	// start-time check.
	c.budgetLedger.addTokens(500)
	if err := dispatchAdmissionErrorFor(t.Context(), c); err == nil {
		t.Fatal("native action was admitted after the token budget was exhausted")
	}
}

func TestExactStructuredDispatchSkipsModelBudgetHold(t *testing.T) {
	t.Parallel()
	c := &Coordinator{session: &TeamSession{Config: agent.TeamConfig{
		Generation: agent.GenerationParams{MaxTokens: "4096"},
	}}}
	c.SetBudget(0, 4096)
	c.budgetLedger.addTokens(3596) // 500 left: below a 4096-output model hold.
	c.structuredStepRunner = &coordinatorDeclaredToolRunner{c: c}
	structured := TaskDef{Agent: "worker", Goal: "probe", Execution: ExecutionContract{
		Steps: []ExecutionStep{{ID: "probe", Tool: "probe", Effect: ExecutionEffectRead}},
	}}
	if admission := c.admitDispatch(structured, structured.Goal); admission != nil {
		t.Fatalf("exact-tool structured admission = %#v, want no model-output hold", admission)
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after admitting exact structured steps, want 0", got)
	}
	if err := dispatchAdmissionErrorFor(t.Context(), c); err != nil {
		t.Fatalf("low-budget exact structured task was refused: %v", err)
	}
	// A structured task whose runner is not the exact declared-tool runner can
	// still invoke a model for repair or selection, so it keeps the hold.
	c.structuredStepRunner = StructuredStepRunnerFunc(func(context.Context, StructuredStepRequest) (ExecutionStepResult, error) {
		return ExecutionStepResult{}, nil
	})
	admission := c.admitDispatch(structured, structured.Goal)
	if admission == nil || admission.refusal == nil {
		t.Fatalf("model-backed structured admission = %#v, want a budget refusal", admission)
	}
	c.releaseDispatch(admission)
}

// gatedWorker blocks every worker until released and counts how many started.
type gatedWorker struct {
	started atomic.Int64
	release chan struct{}
}

func (w *gatedWorker) run(ctx context.Context) (*fantasy.AgentResult, error) {
	w.started.Add(1)
	select {
	case <-w.release:
		return &fantasy.AgentResult{Response: fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: "completed"}}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w *gatedWorker) Generate(ctx context.Context, _ fantasy.AgentCall) (*fantasy.AgentResult, error) {
	return w.run(ctx)
}

func (w *gatedWorker) Stream(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
	return w.run(ctx)
}

// newDispatchAdmissionScheduler builds a two-worker scheduler with room for two
// concurrent workers. Each dispatch estimates 102 tokens: 2 for the goal text
// and the worker's configured 100 output tokens.
func newDispatchAdmissionScheduler(t *testing.T, tokenLimit int64) (*Coordinator, *dagScheduler, []*TodoItem, *gatedWorker) {
	t.Helper()
	return newDispatchAdmissionSchedulerWithGoals(t, tokenLimit, "task one", "task two", nil)
}

func newDispatchAdmissionSchedulerWithGoals(t *testing.T, tokenLimit int64, first, second string, duplicates map[int]bool) (*Coordinator, *dagScheduler, []*TodoItem, *gatedWorker) {
	t.Helper()
	c := &Coordinator{
		session: &TeamSession{
			Workspace: dagSchedulerTestWorkspace(t),
			Config:    agent.TeamConfig{Name: "dispatch-admission"},
			Agents: map[string]*agent.AgentDef{
				"worker": {Name: "worker", Role: "worker", Generation: agent.GenerationParams{Model: "test", MaxTokens: "100"}},
			},
		},
		taskTracker:   NewTaskTracker(),
		reportStatus:  func(StatusEvent) {},
		maxConcurrent: 2,
		sessionTime:   time.Now(),
		taskCache:     newDefaultTaskCache(taskCacheDependencies{}),
	}
	c.SetBudget(0, tokenLimit)
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "worker", Desc: first},
		{Agent: "worker", Desc: second},
	})
	tasks := []TaskDef{
		{Agent: "worker", Goal: first},
		{Agent: "worker", Goal: second},
	}
	worker := &gatedWorker{release: make(chan struct{})}
	c.workerAgentOverride = worker
	return c, mustNewDAGScheduler(t, c, tasks, items, duplicates), items, worker
}

func waitForStarted(t *testing.T, w *gatedWorker, want int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for w.started.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("started workers = %d, want %d", w.started.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDAGSchedulerDispatchAdmissionCompetesForRemainingBudget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		tokenLimit  int64
		wantStarted int
	}{
		{name: "room for only one worker", tokenLimit: 150, wantStarted: 1},
		{name: "room for both workers", tokenLimit: 500, wantStarted: 2},
		{name: "no token limit is compatible", tokenLimit: 0, wantStarted: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, scheduler, items, worker := newDispatchAdmissionScheduler(t, tt.tokenLimit)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(func() {
				cancel()
				close(worker.release)
				for scheduler.inProgress > 0 {
					scheduler.settleDrainedResult(<-scheduler.eventCh)
				}
			})

			scheduler.launchReady(ctx)
			waitForStarted(t, worker, int64(tt.wantStarted))
			if scheduler.inProgress != tt.wantStarted {
				t.Fatalf("in_progress = %d, want %d", scheduler.inProgress, tt.wantStarted)
			}
			if got := len(scheduler.sem); got != tt.wantStarted {
				t.Fatalf("held team slots = %d, want %d (a refused dispatch must return its slot)", got, tt.wantStarted)
			}
			wantReserved := int64(0)
			if tt.tokenLimit > 0 {
				wantReserved = int64(102 * tt.wantStarted)
			}
			if got := c.Budget().Reserved(); got != wantReserved {
				t.Fatalf("Reserved() = %d, want exactly %d for the started workers", got, wantReserved)
			}
			if got := c.TokensUsed(); got != 0 {
				t.Fatalf("TokensUsed() = %d, want 0 before any provider usage", got)
			}
			if tt.wantStarted == 1 {
				// The refused worker stays pending in both projections and pins the scan.
				if scheduler.states[1] != TaskPending || items[1].Status != TaskPending {
					t.Fatalf("refused task state = %s/%s, want pending/pending", scheduler.states[1], items[1].Status)
				}
				if scheduler.pendingFrom != 1 {
					t.Fatalf("pendingFrom = %d, want 1", scheduler.pendingFrom)
				}
			}
		})
	}
}

func TestDAGSchedulerRefusedDispatchStartsAfterRunningHoldIsReleased(t *testing.T) {
	t.Parallel()
	c, scheduler, items, worker := newDispatchAdmissionScheduler(t, 150)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	scheduler.launchReady(ctx)
	waitForStarted(t, worker, 1)
	close(worker.release)
	for done := 0; done < 2; done++ {
		select {
		case res := <-scheduler.eventCh:
			scheduler.handleEvent(ctx, res)
		case <-time.After(30 * time.Second):
			t.Fatalf("completion %d did not arrive", done+1)
		}
	}
	if got := worker.started.Load(); got != 2 {
		t.Fatalf("started workers = %d, want both to run one after the other", got)
	}
	for i, item := range items {
		if item.Status != TaskDone {
			t.Fatalf("item[%d] status = %s, want done", i, item.Status)
		}
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after both settled, want 0", got)
	}
}

func seedPinnedCachedTask(t *testing.T, c *Coordinator, envelope TaskExecutionEnvelope, agentKey, task, output string) {
	t.Helper()
	c.TaskCache().Store(TaskCacheStoreRequest{
		AgentKey: agentKey, Task: task, Output: output,
		LogicalToolsetDigest: envelope.LogicalToolsetDigest, ResourceScopeDigest: envelope.ResourceScopeDigest,
	})
	cache := c.TaskCache().(*defaultTaskCache)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for i := range cache.entries[agentKey] {
		if cache.entries[agentKey][i].taskDesc == task {
			cache.entries[agentKey][i].pinned = true
		}
	}
}

// TestFirstModelStepHandoffIgnoresSiblingHold drives the real PrepareStep
// admission boundary: the first step is admitted against usage and other
// in-flight steps, so a sibling's provisional dispatch hold never keeps it out.
func TestFirstModelStepHandoffIgnoresSiblingHold(t *testing.T) {
	t.Parallel()
	c := &Coordinator{
		session: &TeamSession{
			Workspace: t.TempDir(),
			Config: agent.TeamConfig{
				Name:       "dispatch-handoff",
				Generation: agent.GenerationParams{MaxTokens: "4096"},
			},
		},
		taskTracker:  NewTaskTracker(),
		reportStatus: func(StatusEvent) {},
	}
	td := TaskDef{Agent: "worker"}
	desc := strings.Repeat("d", 4000)
	hold := c.dispatchTokenEstimate(td, desc)
	c.SetBudget(0, 2*hold+1)
	first := c.admitDispatch(td, desc)
	sibling := c.admitDispatch(td, desc)
	if first == nil || first.refusal != nil || sibling == nil || sibling.refusal != nil {
		t.Fatalf("dispatch admissions = %+v / %+v, want both admitted", first, sibling)
	}
	// The step's own request is larger than the sibling's provisional hold, so
	// counting that hold would keep it out.
	stream := &attemptBudgetStreamAgent{
		messages: []fantasy.Message{fantasy.NewUserMessage(strings.Repeat("x", 4100))},
		usages:   make([]fantasy.Usage, 1),
	}
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "prompt"}})[0]
	ctx := context.WithValue(withDispatchAdmission(t.Context(), first), todoIDKey{}, item.ID)
	done := make(chan error, 1)
	go func() {
		_, _, err := c.runAgentWithStatusAndHistory(ctx, stream, "worker", "prompt", nil, &taskTiming{})
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run agent with a sibling hold outstanding: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the first step waited for a sibling dispatch hold")
	}
	if stream.prepareCalls != 1 {
		t.Fatalf("PrepareStep calls = %d, want the step prepared once", stream.prepareCalls)
	}
	if got := c.Budget().Reserved(); got != hold {
		t.Fatalf("Reserved() = %d, want only the settled sibling hold %d", got, hold)
	}
	// The sibling settles without a model call, like an exact cache hit.
	c.releaseDispatch(sibling)
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after completion, want 0", got)
	}
}

// TestFirstModelStepAdmissionDoesNotWaitWhileHoldingBackendSlot reproduces the
// dispatch cycle through the real backend admission: a worker reserves its
// first step while it holds the only backend slot, and the sibling cannot
// reach its own step until that slot is released. The step must not wait for
// the sibling's provisional hold, or both workers wait for each other.
func TestFirstModelStepAdmissionDoesNotWaitWhileHoldingBackendSlot(t *testing.T) {
	t.Parallel()
	registry := NewExecutionRegistry()
	if err := registry.Register(fakeLanguageModelBackend{fakeExecutionBackend{name: "local", kind: execution.BackendKindLLM, caps: execution.BackendCapabilities{DirectLanguageModel: true}}}); err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{
		session: &TeamSession{
			Workspace: t.TempDir(),
			Config: agent.TeamConfig{
				Name:       "dispatch-cycle",
				Generation: agent.GenerationParams{MaxTokens: "4096"},
				Providers:  map[string]config.ProviderConfig{"local": {MaxConcurrent: 1}},
			},
		},
		taskTracker:  NewTaskTracker(),
		reportStatus: func(StatusEvent) {},
	}
	c.SetExecutionRegistry(registry)
	backendSlots, err := c.executionBackendSemaphore(execution.ExecutionTarget{Backend: "local", Model: "test"})
	if err != nil {
		t.Fatalf("executionBackendSemaphore: %v", err)
	}
	if cap(backendSlots) != 1 {
		t.Fatalf("backend semaphore capacity = %d, want 1", cap(backendSlots))
	}
	td := TaskDef{Agent: "worker"}
	desc := strings.Repeat("d", 4000)
	hold := c.dispatchTokenEstimate(td, desc)
	c.SetBudget(0, 2*hold+1)
	first := c.admitDispatch(td, desc)
	sibling := c.admitDispatch(td, desc)
	if first == nil || first.refusal != nil || sibling == nil || sibling.refusal != nil {
		t.Fatalf("dispatch admissions = %+v / %+v, want both admitted", first, sibling)
	}
	stream := &attemptBudgetStreamAgent{
		messages: []fantasy.Message{fantasy.NewUserMessage(strings.Repeat("x", 4100))},
		usages:   make([]fantasy.Usage, 1),
	}
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "prompt"}})[0]
	ctx := context.WithValue(withDispatchAdmission(t.Context(), first), todoIDKey{}, item.ID)
	held, err := acquireSem(ctx, backendSlots)
	if err != nil {
		t.Fatalf("acquire backend slot: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := c.runAgentWithStatusAndHistory(ctx, stream, "worker", "prompt", nil, &taskTiming{})
		done <- err
	}()
	// The sibling needs the slot the first worker holds before it can release
	// its own hold, so only admitting the step immediately lets both finish.
	siblingReached := make(chan struct{})
	go func() {
		slot, err := acquireSem(ctx, backendSlots)
		if err != nil {
			return
		}
		close(siblingReached)
		slot.release()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first step admission with the backend slot held: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the first step waited for a sibling dispatch hold while holding the backend slot")
	}
	held.release()
	c.releaseDispatch(sibling)
	select {
	case <-siblingReached:
	case <-time.After(30 * time.Second):
		t.Fatal("the sibling never acquired the released backend slot")
	}
	if stream.prepareCalls != 1 {
		t.Fatalf("PrepareStep calls = %d, want the step prepared once", stream.prepareCalls)
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after completion, want 0", got)
	}
}

// A start-time check must not count provisional dispatch holds. A deterministic
// task takes no hold, so a sibling's estimate may not refuse it; only usage and
// admitted steps decide. Stop policy still counts holds, because the run has
// already started that work.
func TestBudgetAdmissionIgnoresProvisionalDispatchHolds(t *testing.T) {
	t.Parallel()
	c := &Coordinator{
		session: &TeamSession{
			Config: agent.TeamConfig{Name: "admission-holds"},
			Agents: map[string]*agent.AgentDef{
				"worker": {Name: "worker", Role: "worker", Generation: agent.GenerationParams{Model: "test", MaxTokens: "4096"}},
			},
		},
		sessionTime: time.Now(),
	}
	c.SetBudget(0, 8300)
	admission := c.admitDispatch(TaskDef{Agent: "worker", Goal: "held sibling"}, "held sibling")
	if admission == nil || admission.refusal != nil {
		t.Fatalf("dispatch admission = %#v, want an accepted hold", admission)
	}
	defer c.releaseDispatch(admission)
	hold := admission.hold.amount
	if hold < 4000 {
		t.Fatalf("hold = %d, want the worker's 4096-token output cap plus its prompt", hold)
	}
	step, err := c.reserveTokenStep(4500)
	if err != nil {
		t.Fatalf("step reservation: %v", err)
	}
	defer c.releaseTokenStep(&step)
	if hold+4500 < 8300 {
		t.Fatalf("hold %d plus step 4500 does not reach the 8300-token limit", hold)
	}

	if err := budgetAdmissionErrorFor(c); err != nil {
		t.Fatalf("start check refused a task while only a provisional hold filled the ledger: %v", err)
	}
	if exceeded, _ := c.Budget().Exceeded(0); !exceeded {
		t.Fatal("stop policy stopped counting provisional holds")
	}

	// Genuine exhaustion: usage and admitted steps alone reach the limit.
	second, err := c.reserveTokenStep(8300 - 4500)
	if err != nil {
		t.Fatalf("second step reservation: %v", err)
	}
	defer c.releaseTokenStep(&second)
	if err := budgetAdmissionErrorFor(c); err == nil || !isBudgetAdmissionError(err) {
		t.Fatalf("start check error = %v, want a budget admission refusal", err)
	}
}

// A native action needs no model call of its own, so a sibling's dispatch hold
// filling the ledger must not refuse it at start. Stop policy keeps counting
// that hold while the action runs.
func TestDAGSchedulerRunsNativeActionWhileSiblingHoldFillsLedger(t *testing.T) {
	t.Parallel()
	provider := &recordingActionProvider{result: ActionResult{Outputs: map[string]any{"applied": true}}}
	c, session := newActionProviderCoordinator(t, provider, "run-native-action-admission")
	c.reportStatus = func(StatusEvent) {}
	c.sessionData = NewSession()
	c.taskCache = newDefaultTaskCache(taskCacheDependencies{})
	c.maxConcurrent = 1
	c.sessionTime = time.Now()
	c.SetBudget(0, 8300)
	session.Agents["verifier"].Generation.MaxTokens = "4096"
	admission := c.admitDispatch(TaskDef{Agent: "verifier", Goal: "held sibling"}, "held sibling")
	if admission == nil || admission.refusal != nil {
		t.Fatalf("dispatch admission = %#v, want an accepted hold", admission)
	}
	defer c.releaseDispatch(admission)
	step, err := c.reserveTokenStep(4500)
	if err != nil {
		t.Fatalf("step reservation: %v", err)
	}
	defer c.releaseTokenStep(&step)
	if admission.hold.amount+4500 < 8300 {
		t.Fatalf("hold %d plus step 4500 does not reach the 8300-token limit", admission.hold.amount)
	}

	action := &Action{Capability: "structured-actions", Type: "apply"}
	task := TaskDef{Agent: "executor", Goal: "apply", Phase: PhaseExecute, Action: action}
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{
		{PlanTaskID: "execute", Agent: task.Agent, Desc: task.Goal, Phase: task.Phase, ContractID: "execute", Action: action},
	})
	s := mustNewDAGScheduler(t, c, []TaskDef{task}, items, nil)
	if exceeded, _ := c.Budget().Exceeded(0); !exceeded {
		t.Fatal("stop policy stopped counting the provisional hold")
	}

	results, err := s.run(t.Context())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if results[0].err != nil {
		t.Fatalf("native action error = %v, want the action to run under a sibling hold", results[0].err)
	}
	if provider.executed != 1 {
		t.Fatalf("provider calls = %d, want the action executed once", provider.executed)
	}
	if items[0].Status != TaskDone {
		t.Fatalf("item status = %s, want done", items[0].Status)
	}
}

// A worker that parks on the shared backend yields its team slot to a pending
// action. The sibling's streamed step plus that worker's provisional hold then
// fill the ledger: only a start check that leaves provisional holds out admits
// the action.
func TestDAGSchedulerRunsPendingActionThroughCapacityYield(t *testing.T) {
	t.Parallel()
	provider := &signalledActionProvider{ran: make(chan struct{})}
	provider.result = ActionResult{Outputs: map[string]any{"applied": true}}
	c, session := newActionProviderCoordinator(t, provider, "run-capacity-yield")
	c.reportStatus = func(StatusEvent) {}
	c.sessionData = NewSession()
	// A limit is configured before the run so dispatch holds and model steps are
	// real ledger entries; the test lowers it while the workers are in flight.
	c.SetBudget(0, 1_000_000)
	c.taskCache = newDefaultTaskCache(taskCacheDependencies{})
	c.maxConcurrent = 2
	c.sessionTime = time.Now()
	session.Agents["preparer"].Generation.MaxTokens = "4096"
	session.Agents["auditor"].Generation.MaxTokens = "4096"

	backend := make(chan struct{}, 1)
	action := &Action{Capability: "structured-actions", Type: "apply"}
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "preparer", Desc: "stream a step"},
		{Agent: "auditor", Desc: "wait for the backend"},
		{PlanTaskID: "execute", Agent: "executor", Desc: "apply", Phase: PhaseExecute, ContractID: "execute", Action: action},
	})
	streamingID, waitingID := items[0].ID, items[1].ID
	stepReserved := make(chan struct{})
	limitSet := make(chan struct{})
	worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		switch id {
		case streamingID:
			slot, err := acquireSem(ctx, backend)
			if err != nil {
				return nil, err
			}
			defer slot.release()
			if call.PrepareStep == nil {
				return nil, errors.New("stream call has no step preparation")
			}
			if _, _, err := call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{
				Model:      attemptBudgetTestModel{},
				StepNumber: 0,
				Messages:   []fantasy.Message{fantasy.NewUserMessage(strings.Repeat("x", 4000))},
			}); err != nil {
				return nil, err
			}
			close(stepReserved)
			<-provider.ran
			return textAgentResult("streamed"), nil
		case waitingID:
			<-limitSet
			// The backend is held by the streaming sibling, so this task yields
			// its team slot while it waits and lets the pending action start.
			if err := tools.AcquireTaskResource(ctx, backend); err != nil {
				return nil, err
			}
			<-backend
			return textAgentResult("resumed"), nil
		}
		return nil, fmt.Errorf("unexpected task %q", id)
	}})
	c.workerAgentOverride = worker

	tasks := []TaskDef{
		{Agent: "preparer", Goal: "stream a step"},
		{Agent: "auditor", Goal: "wait for the backend"},
		{Agent: "executor", Goal: "apply", Phase: PhaseExecute, Action: action},
	}
	s := mustNewDAGScheduler(t, c, tasks, items, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	finished := make(chan struct{})
	var runErr error
	go func() {
		defer close(finished)
		_, runErr = s.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(20 * time.Second):
			t.Error("scheduler did not stop after the test released its tasks")
		}
	})

	awaitChannel(t, stepReserved, "the streaming worker never reserved a step")
	steps, holds := ledgerShares(c)
	if steps == 0 {
		t.Fatalf("the streaming worker reserved no step tokens (holds=%d)", holds)
	}
	if holds < 2 {
		t.Fatalf("pending hold = %d, want the parked sibling's dispatch hold", holds)
	}
	c.SetBudget(0, steps+holds-1)
	if exceeded, _ := c.Budget().Exceeded(0); !exceeded {
		t.Fatal("stop policy stopped counting the provisional hold")
	}
	close(limitSet)

	awaitChannel(t, provider.ran, "the action never started while the held worker filled the ledger")
	awaitChannel(t, finished, "the scheduler did not drain after the action completed")
	if runErr != nil {
		t.Fatalf("run: %v", runErr)
	}
	if provider.executed != 1 {
		t.Fatalf("provider calls = %d, want the action executed once", provider.executed)
	}
	for i, item := range items {
		if item.Status != TaskDone {
			t.Fatalf("item[%d] status = %s, want done", i, item.Status)
		}
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after the run, want everything settled", got)
	}
}

// ledgerShares reports the ledger's admitted steps and provisional holds.
func ledgerShares(c *Coordinator) (steps, holds int64) {
	l := c.tokenBudgetRoot()
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return l.stepTokens, l.holdTokens
}

// awaitChannel fails the test when ch never closes.
func awaitChannel(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatal(what)
	}
}

// signalledActionProvider reports the action's completion so a scheduler test
// can observe it while sibling capacity is still held.
type signalledActionProvider struct {
	recordingActionProvider
	ran chan struct{}
}

func (p *signalledActionProvider) Execute(ctx context.Context, action Action) (interface{}, error) {
	result, err := p.recordingActionProvider.Execute(ctx, action)
	select {
	case <-p.ran:
	default:
		close(p.ran)
	}
	return result, err
}

func TestDAGSchedulerCachedTaskRunsWhenDispatchHoldRefused(t *testing.T) {
	t.Parallel()
	c, scheduler, items, worker := newDispatchAdmissionScheduler(t, 50)
	close(worker.release)
	seedPinnedCachedTask(t, c, scheduler.envelopes[0], "worker", "task one", "cached result")

	results, err := scheduler.run(t.Context())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := worker.started.Load(); got != 0 {
		t.Fatalf("cached or refused dispatch invoked the provider %d time(s)", got)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	if results[0].err != nil || results[0].output != "cached result" {
		t.Fatalf("cached result = %q, err = %v", results[0].output, results[0].err)
	}
	if !isBudgetAdmissionError(results[1].err) {
		t.Fatalf("uncached result error = %v, want budget admission error", results[1].err)
	}
	if items[0].Status != TaskDone {
		t.Fatalf("cached item status = %s, want done", items[0].Status)
	}
	if items[1].Status != TaskError {
		t.Fatalf("uncached item status = %s, want terminal error", items[1].Status)
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d, want no partial charge", got)
	}
}

func TestDAGSchedulerCachedTaskDoesNotBypassWallClockExhaustion(t *testing.T) {
	t.Parallel()
	c, scheduler, items, worker := newDispatchAdmissionScheduler(t, 50)
	close(worker.release)
	c.SetBudget(1, 50)
	c.sessionTime = time.Now().Add(-2 * time.Second)
	seedPinnedCachedTask(t, c, scheduler.envelopes[0], "worker", "task one", "cached result")

	results, err := scheduler.run(t.Context())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := worker.started.Load(); got != 0 {
		t.Fatalf("wall-clock exhaustion invoked the provider %d time(s)", got)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	if results[0].output != "" || !isBudgetAdmissionError(results[0].err) {
		t.Fatalf("cached result = %q, err = %v, want no output and a budget admission error", results[0].output, results[0].err)
	}
	if items[0].Status != TaskError {
		t.Fatalf("cached item status = %s, want terminal error", items[0].Status)
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d, want no partial charge", got)
	}
}

func TestDAGSchedulerRefusedDispatchCacheSkipsSemanticProbe(t *testing.T) {
	t.Parallel()
	c, scheduler, items, worker := newDispatchAdmissionSchedulerWithGoals(t, 50, "task one", "task two", map[int]bool{})
	var semanticCalls atomic.Int64
	c.taskCache = newDefaultTaskCache(taskCacheDependencies{
		SimilarTask: func(context.Context, string, []string, time.Duration) (int, error) {
			semanticCalls.Add(1)
			return 0, nil
		},
	})
	c.storeTaskCache("worker", "cached sibling", "cached result")
	results, err := scheduler.run(t.Context())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := semanticCalls.Load(); got != 0 {
		t.Fatalf("semantic cache probes = %d, want none under a refused dispatch", got)
	}
	if got := worker.started.Load(); got != 0 {
		t.Fatalf("refused dispatch invoked the provider %d time(s)", got)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	for _, res := range results {
		if res.output != "" || !isBudgetAdmissionError(res.err) {
			t.Fatalf("result = %q, %v, want no output and a budget admission error", res.output, res.err)
		}
	}
	for i, item := range items {
		if item.Status != TaskError {
			t.Fatalf("item[%d] status = %s, want terminal error", i, item.Status)
		}
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d, want no partial charge", got)
	}
}

func TestDAGSchedulerRefusedInFlightOwnerReleasesWaiters(t *testing.T) {
	t.Parallel()
	c, scheduler, items, worker := newDispatchAdmissionSchedulerWithGoals(t, 50, "same task", "same task", map[int]bool{})
	close(worker.release)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	results, err := scheduler.run(ctx)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	for _, res := range results {
		if res.output != "" || !isBudgetAdmissionError(res.err) {
			t.Fatalf("result = %q, %v, want no output and a budget admission error", res.output, res.err)
		}
	}
	if got := worker.started.Load(); got != 0 {
		t.Fatalf("refused tasks invoked the provider %d time(s)", got)
	}
	for i, item := range items {
		if item.Status != TaskError {
			t.Fatalf("item[%d] status = %s, want terminal error", i, item.Status)
		}
	}
	scheduler.inflightMu.Lock()
	inflight := len(scheduler.inflight)
	scheduler.inflightMu.Unlock()
	if inflight != 0 {
		t.Fatalf("in-flight waiters left behind: %d", inflight)
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d, want no partial charge", got)
	}
}

// A deferred refusal that misses the exact cache must hand its refusal to an
// identical in-flight waiter and retire the entry, so the waiter neither
// probes the cache again nor runs.
func TestSchedulerDeferredAdmissionReleasesInFlightWaiter(t *testing.T) {
	t.Parallel()
	ownerResults := make(chan agentTaskResult, 1)
	scheduler := &dagScheduler{inflight: map[string]chan agentTaskResult{"k": ownerResults}, eventCh: make(chan agentTaskResult, 4)}
	waiter := make(chan agentTaskResult, 1)
	go func() { waiter <- <-ownerResults }()

	owner := agentTaskResult{agentName: "worker", todoID: "owner", err: budgetAdmissionError{reason: "token budget admission refused"}}
	scheduler.finishDeferredAdmission("k", true, owner)

	select {
	case got := <-waiter:
		if !isBudgetAdmissionError(got.err) {
			t.Fatalf("waiter error = %v, want the owner's budget admission refusal", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the in-flight waiter was never released")
	}
	select {
	case got := <-scheduler.eventCh:
		if got.todoID != "owner" {
			t.Fatalf("reported todoID = %q, want the owner's result", got.todoID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the owner's refusal never reached the scheduler")
	}
	scheduler.inflightMu.Lock()
	inflight := len(scheduler.inflight)
	scheduler.inflightMu.Unlock()
	if inflight != 0 {
		t.Fatalf("in-flight entries left behind: %d", inflight)
	}
}

// TestStepHandoffRefusalReadsLedgerCountersUnderLock settles steps from one
// goroutine while another keeps asking for a step that cannot fit, so a
// refusal must read the counters under the ledger lock.
func TestStepHandoffRefusalReadsLedgerCountersUnderLock(t *testing.T) {
	t.Parallel()
	var l budgetLedger
	l.setLimits(0, 1000)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 500 {
			reserved, err := l.reserve(10)
			if err != nil {
				return
			}
			l.commit(&reserved, 1)
		}
	}()
	go func() {
		defer wg.Done()
		hold, err := l.reserveDispatch(400)
		if err != nil {
			t.Errorf("dispatch hold: %v", err)
			return
		}
		for range 500 {
			if _, err := l.reserveStepHandoff(&hold, 2000, dispatchPriorityNormal); err == nil {
				t.Error("a 2000-token step fit a 1000-token ledger")
				return
			}
		}
	}()
	wg.Wait()
	if got := l.Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after every reservation settled, want 0", got)
	}
}

func TestDAGSchedulerDispatchAdmissionRefusesWhenNothingCanFree(t *testing.T) {
	t.Parallel()
	c, scheduler, items, worker := newDispatchAdmissionScheduler(t, 50)
	close(worker.release)
	results, err := scheduler.run(t.Context())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := worker.started.Load(); got != 0 {
		t.Fatalf("a refused dispatch invoked the provider %d time(s)", got)
	}
	for i, result := range results {
		if !isBudgetAdmissionError(result.err) {
			t.Fatalf("result[%d] error = %v, want budget admission error", i, result.err)
		}
		if items[i].Status != TaskError {
			t.Fatalf("item[%d] status = %s, want terminal error", i, items[i].Status)
		}
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d, want no partial charge", got)
	}
	if got := len(scheduler.sem); got != 0 {
		t.Fatalf("held team slots = %d, want 0", got)
	}
}

func newExactStructuredAdmissionScheduler(t *testing.T, used, limit int64) (*Coordinator, *dagScheduler, *TodoItem) {
	t.Helper()
	contract := ExecutionContract{Steps: []ExecutionStep{{
		ID: "probe", Tool: "probe", Effect: ExecutionEffectRead,
		Outputs: []ExecutionStepOutput{{Name: "value", Kind: ExecutionOutputFact, Schema: "integer"}},
	}}}
	c := &Coordinator{
		session: &TeamSession{
			Workspace: dagSchedulerTestWorkspace(t),
			Config:    agent.TeamConfig{Name: "dispatch-admission-exact"},
			Agents: map[string]*agent.AgentDef{
				"worker": {Name: "worker", Role: "worker", Tools: "probe", Generation: agent.GenerationParams{Model: "test", MaxTokens: "100"}},
			},
		},
		coreTools: []fantasy.AgentTool{&artifactAwareStructuredTestTool{structuredTestTool: &structuredTestTool{name: "probe", run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse(`{"value":1}`), nil
		}}}},
		taskTracker:   NewTaskTracker(),
		reportStatus:  func(StatusEvent) {},
		maxConcurrent: 1,
		sessionTime:   time.Now(),
		taskCache:     newDefaultTaskCache(taskCacheDependencies{}),
	}
	c.SetBudget(0, limit)
	c.budgetLedger.addTokens(used)
	c.structuredStepRunner = &coordinatorDeclaredToolRunner{c: c}
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "probe", Execution: contract}})
	tasks := []TaskDef{{Agent: "worker", Goal: "probe", Execution: contract}}
	return c, mustNewDAGScheduler(t, c, tasks, items, nil), items[0]
}

func TestDAGSchedulerExactStructuredDispatchSkipsModelBudgetHold(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		used        int64
		limit       int64
		wantRun     bool
		wantRefused bool
	}{
		// The exact tool runs without model output, so a budget too small for
		// the 102-token model estimate must not refuse it.
		{name: "low budget still runs exact tools", used: 9, limit: 10, wantRun: true},
		// Genuine exhaustion still reaches the ordinary start-time check.
		{name: "exhausted budget refuses", used: 10, limit: 10, wantRefused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, scheduler, item := newExactStructuredAdmissionScheduler(t, tt.used, tt.limit)
			results, err := scheduler.run(t.Context())
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if len(results) != 1 {
				t.Fatalf("results = %d, want 1", len(results))
			}
			refused := isBudgetAdmissionError(results[0].err)
			if refused != tt.wantRefused {
				t.Fatalf("result error = %v, want budget refusal=%v", results[0].err, tt.wantRefused)
			}
			if tt.wantRun && results[0].err != nil {
				t.Fatalf("exact structured task error = %v", results[0].err)
			}
			if tt.wantRun && item.Status != TaskDone {
				t.Fatalf("item status = %s, want done", item.Status)
			}
			if tt.wantRefused && item.Status != TaskError {
				t.Fatalf("item status = %s, want terminal error", item.Status)
			}
			if got := c.Budget().Reserved(); got != 0 {
				t.Fatalf("Reserved() = %d, want no partial charge", got)
			}
		})
	}
}

func TestDAGSchedulerCancellationReleasesDispatchHoldsAndKeepsUsage(t *testing.T) {
	t.Parallel()
	c, scheduler, _, worker := newDispatchAdmissionScheduler(t, 500)
	c.budgetLedger.addTokens(25)
	ctx, cancel := context.WithCancel(t.Context())
	resultCh := make(chan error, 1)
	go func() {
		_, err := scheduler.run(ctx)
		resultCh <- err
	}()
	waitForStarted(t, worker, 2)
	if got := c.Budget().Reserved(); got != 204 {
		t.Fatalf("Reserved() = %d while both run, want 204", got)
	}
	cancel()
	select {
	case err := <-resultCh:
		if err == nil {
			t.Fatal("cancelled run returned no error")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
	if got := c.Budget().Reserved(); got != 0 {
		t.Fatalf("Reserved() = %d after cancellation, want 0", got)
	}
	if got := c.TokensUsed(); got != 25 {
		t.Fatalf("TokensUsed() = %d, want the observed 25 preserved", got)
	}
}
