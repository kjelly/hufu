package team

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
)

const (
	contentionModelID  = "test"
	contentionProvider = "shared-fixture"
)

var contentionCompetitors = []string{"sibling", "producer", "descendant"}

// contentionLedger counts what happened outside the coordinator's own
// bookkeeping: worker dispatches, provider transport sends and 429 replies.
type contentionLedger struct {
	mu        sync.Mutex
	dispatch  map[string]int
	sends     map[string]int
	rejected  int
	publishes int
	// reject429 decides whether the next send of an agent is answered 429.
	reject429 func(agentName string, send int) bool
	// sendAfter holds an agent's send back until the sends so far satisfy it,
	// so a scenario can fix the order in which workers reach the provider.
	sendAfter map[string]func(sends map[string]int) bool
}

func (l *contentionLedger) setReject429(reject func(agentName string, send int) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reject429 = reject
}

func (l *contentionLedger) counts() (dispatch, sends map[string]int, rejected, publishes int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dispatch, sends = map[string]int{}, map[string]int{}
	for k, v := range l.dispatch {
		dispatch[k] = v
	}
	for k, v := range l.sends {
		sends[k] = v
	}
	return dispatch, sends, l.rejected, l.publishes
}

// contentionModel is the offline provider. Every Generate is one transport
// send; a scripted send is rejected with HTTP 429 carrying a credential in its
// body, which must never reach durable state.
type contentionModel struct {
	costAdmissionLanguageModel
	c      *Coordinator
	ledger *contentionLedger
}

func (m *contentionModel) Generate(ctx context.Context, _ fantasy.Call) (*fantasy.Response, error) {
	_, agentName, err := dagFaultBaselineTodoIDFromContext(ctx, m.c)
	if err != nil {
		return nil, err
	}
	m.ledger.mu.Lock()
	for m.ledger.sendAfter[agentName] != nil && !m.ledger.sendAfter[agentName](m.ledger.sends) {
		m.ledger.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Millisecond):
		}
		m.ledger.mu.Lock()
	}
	m.ledger.sends[agentName]++
	send := m.ledger.sends[agentName]
	reject := m.ledger.reject429 != nil && m.ledger.reject429(agentName, send)
	if reject {
		m.ledger.rejected++
	}
	m.ledger.mu.Unlock()
	if reject {
		return nil, &fantasy.ProviderError{
			StatusCode:      http.StatusTooManyRequests,
			Message:         fmt.Sprintf(`rate limited: api_key="%s"`, dagFaultBaselineSecret),
			ResponseHeaders: map[string]string{"Retry-After": "4"},
		}
	}
	return &fantasy.Response{
		FinishReason: fantasy.FinishReasonStop,
		Content:      []fantasy.Content{fantasy.TextContent{Text: agentName + " completed"}},
		Usage:        fantasy.Usage{InputTokens: 60, OutputTokens: 20, TotalTokens: 80},
	}, nil
}

// contentionRun is one coordinator generation over a durable workspace.
type contentionRun struct {
	c      *Coordinator
	ledger *contentionLedger
	clock  *fakeQuotaClock
}

// newContentionRun builds a coordinator generation. Its worker makes the step
// admission call a real model agent makes and then sends through the
// production provider admission wrapper, so dispatch holds, step reservations,
// shared 429 backoff and settlement are the runtime's own.
func newContentionRun(t *testing.T, ledger *contentionLedger, clock *fakeQuotaClock, runID, workspace string, restored *SessionData) *contentionRun {
	t.Helper()
	run := &contentionRun{ledger: ledger, clock: clock}
	var model fantasy.LanguageModel
	worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		todoID, agentName, err := dagFaultBaselineTodoIDFromContext(ctx, run.c)
		if err != nil {
			return nil, err
		}
		ledger.mu.Lock()
		ledger.dispatch[agentName]++
		ledger.mu.Unlock()
		stepCtx, _, err := call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{Model: model, Messages: call.Messages})
		if err != nil {
			return nil, err
		}
		if _, err := model.Generate(stepCtx, fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage(call.Prompt)}}); err != nil {
			return nil, err
		}
		if agentName == "publisher" {
			ledger.mu.Lock()
			ledger.publishes++
			ledger.mu.Unlock()
		}
		return dagFaultBaselineSubmitResult(stepCtx, run.c, todoID, "success", agentName+" completed", 60, 20)
	}})
	c := newTestCoordinator(t,
		withCoordinatorWorkspace(workspace),
		withWorker(worker),
		withMaxRetries(0),
		withTeamConfig(func(cfg *agent.TeamConfig) {
			cfg.Name = "dag-fault-baseline"
			cfg.ResultTransport = agent.ResultTransportTool
		}),
	)
	run.c = c
	c.session.Agents = map[string]*agent.AgentDef{}
	for _, name := range append([]string{"publisher"}, contentionCompetitors...) {
		c.session.Agents[name] = &agent.AgentDef{Name: name, Role: "worker", Generation: agent.GenerationParams{Model: contentionModelID, MaxTokens: "100"}, MaxRetries: 0}
	}
	c.projectDir = workspace
	c.executionRunID = runID
	c.maxConcurrent = len(contentionCompetitors)
	if restored == nil {
		restored = NewSession()
	}
	c.SetSessionData(restored)
	c.initEventStore()
	if c.eventStore == nil {
		t.Fatal("event store was not initialized")
	}
	c.initTaskJournal()
	c.taskCache = newDefaultTaskCache(taskCacheDependenciesFor(c))
	c.taskTracker.TodoList().onChange = func() { c.saveCheckpoint() }
	if c.acceptanceSpec == nil {
		if err := c.SetAcceptanceSpec(AcceptanceSpec{RequiredArtifacts: []string{"acceptance-ready.txt"}, RequiredWorkers: []string{"sibling", "producer", "descendant", "publisher"}}); err != nil {
			t.Fatalf("SetAcceptanceSpec: %v", err)
		}
	}
	if c.providerManager != nil {
		t.Fatal("offline scenario must not have a provider manager")
	}
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	bound := providerAdmissionTestContext(t, contentionModelID)
	bound.ProviderIdentity = contentionProvider
	bound.MaxOutputTokens = 100
	model = agent.NewAdmittedLanguageModelWithContext(contentionModelID, &contentionModel{c: c, ledger: ledger}, c.providerAdmission(), bound)
	return run
}

// contentionTasks is the baseline team with three independent competitors and
// a publisher that needs all of them.
func contentionTasks() []TaskDef {
	contract := ExecutionContract{RequiresResult: true}
	tasks := make([]TaskDef, 0, len(contentionCompetitors)+1)
	for _, name := range contentionCompetitors {
		tasks = append(tasks, TaskDef{Agent: name, Goal: "goal-" + name + ": use the shared budget", SideEffect: SideEffectNone, Recovery: RecoveryRetry, Execution: contract})
	}
	return append(tasks, TaskDef{Agent: "publisher", Goal: "goal-publisher: publish verified bundle", DependsOn: []int{0, 1, 2}, SideEffect: SideEffectNone, Recovery: RecoveryRetry, Execution: contract})
}

func startContention(t *testing.T, name string) (*contentionRun, []TaskDef, []*TodoItem) {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "acceptance-ready.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ledger := &contentionLedger{dispatch: map[string]int{}, sends: map[string]int{}}
	clock := newFakeQuotaClock(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC))
	run := newContentionRun(t, ledger, clock, "run-contention-"+name, workspace, nil)
	tasks := contentionTasks()
	return run, tasks, admitAndCreateDAGBaselineTasks(t, run.c, tasks)
}

// restartContention abandons the coordinator, as a crash would, and builds a
// replacement that only sees the durable workspace. The token limit is not
// durable state: the restarted process is given the limit it runs under.
func restartContention(t *testing.T, old *contentionRun, tokenLimit int64) *contentionRun {
	t.Helper()
	workspace, runID := old.c.session.Workspace, old.c.executionRunID
	if err := old.c.Close(); err != nil {
		t.Fatalf("close crashed coordinator: %v", err)
	}
	checkpoint := LoadSession(workspace)
	if checkpoint == nil || len(checkpoint.Tasks) != len(contentionCompetitors)+1 {
		t.Fatalf("durable checkpoint = %#v, want %d tasks", checkpoint, len(contentionCompetitors)+1)
	}
	run := newContentionRun(t, old.ledger, old.clock, runID, workspace, checkpoint)
	run.c.SetBudget(0, tokenLimit)
	return run
}

// runContentionDAG schedules the DAG from the coordinator's current ledger and
// lets every parked provider backoff elapse on the fixed clock. It returns the
// backoff time the run spent waiting.
func runContentionDAG(t *testing.T, run *contentionRun, tasks []TaskDef) time.Duration {
	t.Helper()
	items := run.c.taskTracker.TodoList().Items()
	scheduler := mustNewDAGScheduler(t, run.c, tasks, items, nil)
	for i, item := range items {
		scheduler.states[i] = item.Status
	}
	started := run.clock.Now()
	done := make(chan error, 1)
	go func() {
		_, err := scheduler.run(t.Context())
		done <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("scheduler.run: %v", err)
			}
			return run.clock.Now().Sub(started)
		case <-time.After(time.Millisecond):
		}
		if run.clock.WaiterCount() > 0 {
			run.clock.Advance(time.Second)
		}
		if time.Now().After(deadline) {
			t.Fatal("scheduler.run did not finish")
		}
	}
}

// contentionState is what a generation left behind.
type contentionState struct {
	turns, sends   map[string]int
	rejected       int
	publishes      int
	used           int64
	estimated      int64
	statuses       map[string]TaskStatus
	reservedEvents int
	settledEvents  int
}

// captureContention reads the counts and asserts the invariants every phase
// must keep: nothing is left reserved, usage stays inside the limit, and every
// provider send has exactly one durable reservation and one settlement.
func captureContention(t *testing.T, run *contentionRun) contentionState {
	t.Helper()
	state := contentionState{statuses: map[string]TaskStatus{}}
	state.turns, state.sends, state.rejected, state.publishes = run.ledger.counts()
	state.used = run.c.TokensUsed()
	state.estimated, _ = run.c.Budget().TokenAdjustments()
	for _, item := range run.c.taskTracker.TodoList().Items() {
		state.statuses[item.Agent] = item.Status
	}
	for _, event := range mustReadEvents(t, run.c.eventStore) {
		switch EventType(event.Type) {
		case EventProviderTokenReserved:
			state.reservedEvents++
		case EventProviderInvocationSettled:
			state.settledEvents++
		}
	}
	sends := 0
	for _, n := range state.sends {
		sends += n
	}
	if reserved := run.c.Budget().Reserved(); reserved != 0 {
		t.Fatalf("tokens still reserved after the run = %d, want 0", reserved)
	}
	if limit := run.c.Budget().Limits().MaxTokens; state.used > limit {
		t.Fatalf("tokens used = %d, exceeds the limit %d", state.used, limit)
	}
	if state.reservedEvents != sends || state.settledEvents != sends {
		t.Fatalf("durable reservations/settlements = %d/%d, want one per provider send (%d)", state.reservedEvents, state.settledEvents, sends)
	}
	// A rejected send reports no usage and is charged its reserved estimate;
	// an answered send is charged the 80 tokens the provider reported.
	if want := state.estimated + int64(sends-state.rejected)*80; state.used != want {
		t.Fatalf("tokens used = %d, want %d (estimated %d + %d answered sends)", state.used, want, state.estimated, sends-state.rejected)
	}
	return state
}

func assertContentionStatuses(t *testing.T, state contentionState, want map[string]TaskStatus) {
	t.Helper()
	if !reflect.DeepEqual(state.statuses, want) {
		t.Fatalf("task statuses = %v, want %v", state.statuses, want)
	}
}

func assertContentionCounts(t *testing.T, state contentionState, wantTurns, wantSends map[string]int, wantRejected, wantPublishes int) {
	t.Helper()
	if !reflect.DeepEqual(state.turns, wantTurns) || !reflect.DeepEqual(state.sends, wantSends) || state.rejected != wantRejected || state.publishes != wantPublishes {
		t.Fatalf("worker turns/provider sends/429/publishes = %v/%v/%d/%d, want %v/%v/%d/%d",
			state.turns, state.sends, state.rejected, state.publishes, wantTurns, wantSends, wantRejected, wantPublishes)
	}
}

// assertContentionNoSecret scans every durable file of the workspace and the
// reported run result for the credential carried by the 429 body.
func assertContentionNoSecret(t *testing.T, run *contentionRun, result *RunResult) {
	t.Helper()
	err := filepath.WalkDir(run.c.session.Workspace, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || !entry.Type().IsRegular() {
			return walkErr
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(dagFaultBaselineSecret)) {
			return fmt.Errorf("raw secret leaked into %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(dagFaultBaselineSecret)) {
		t.Fatalf("raw secret leaked into the run result: %s", raw)
	}
}

func assertContentionRun(t *testing.T, run *contentionRun, wantOutcome RunOutcome, wantAcceptance AcceptanceState) *RunResult {
	t.Helper()
	result := finalizeDAGFaultBaselineRun(t, run.c, "contention run")
	if result.Outcome != wantOutcome || result.Acceptance == nil || result.Acceptance.EffectiveState() != wantAcceptance {
		t.Fatalf("run = %s acceptance=%#v, want %s and %s", result.Outcome, result.Acceptance, wantOutcome, wantAcceptance)
	}
	assertContentionNoSecret(t, run, result)
	return result
}

func contentionAll(n int) map[string]int {
	return map[string]int{"sibling": n, "producer": n, "descendant": n, "publisher": n}
}

func contentionPending() map[string]TaskStatus {
	return map[string]TaskStatus{"sibling": TaskPending, "producer": TaskPending, "descendant": TaskPending, "publisher": TaskPending}
}

func contentionDone() map[string]TaskStatus {
	return map[string]TaskStatus{"sibling": TaskDone, "producer": TaskDone, "descendant": TaskDone, "publisher": TaskDone}
}

// contentionWinner is the one competitor whose step the last share admitted.
func contentionWinner(t *testing.T, state contentionState) string {
	t.Helper()
	if len(state.sends) != 1 {
		t.Fatalf("provider sends = %v, want exactly one competitor admitted by the last share", state.sends)
	}
	for name := range state.sends {
		return name
	}
	return ""
}

// contentionLastShare admits one model step and refuses a second: each
// competitor's step is estimated at roughly 1000 tokens.
const (
	contentionLastShare   = 1500
	contentionReplenished = 100000
)

// TestBudgetContentionAnd429FaultInjection is the offline acceptance for shared
// budget contention combined with provider 429, cancellation during backoff
// and restart. It reuses the DAG fault baseline team, the production provider
// admission wrapper and the fixed quota clock; no provider is contacted. The
// opt-in live check stays TestDAGFaultBaselineLiveModelOptIn, which cannot
// inject a 429.
func TestBudgetContentionAnd429FaultInjection(t *testing.T) {
	// Control: the same DAG with ample budget and no fault.
	control, controlTasks, _ := startContention(t, "control")
	control.c.SetBudget(0, contentionReplenished)
	if backoff := runContentionDAG(t, control, controlTasks); backoff != 0 {
		t.Fatalf("control backoff = %s, want none", backoff)
	}
	controlState := captureContention(t, control)
	assertContentionCounts(t, controlState, contentionAll(1), contentionAll(1), 0, 1)
	assertContentionStatuses(t, controlState, contentionDone())
	controlResult := assertContentionRun(t, control, RunOutcomeCompleted, AcceptancePassed)
	if controlState.used != 320 || controlState.estimated != 0 || controlResult.Stats.AttemptsFailed != 0 || len(controlResult.Metrics.FailuresByClass) != 0 {
		t.Fatalf("control tokens=%d estimated=%d failed attempts=%d failures=%v, want 320 reported tokens and no failure",
			controlState.used, controlState.estimated, controlResult.Stats.AttemptsFailed, controlResult.Metrics.FailuresByClass)
	}

	t.Run("429 on the last share stops the run without overspending and resumes after replenishment", func(t *testing.T) {
		run, tasks, _ := startContention(t, "last-share")
		run.c.SetBudget(0, contentionLastShare)
		run.ledger.setReject429(func(_ string, send int) bool { return send == 1 })
		backoff := runContentionDAG(t, run, tasks)

		// All three competitors were dispatched, one step was admitted, and its
		// only send was rejected. The rejection is charged at its estimate, so
		// the resend after the backoff no longer fits and is never sent.
		state := captureContention(t, run)
		winner := contentionWinner(t, state)
		assertContentionCounts(t, state, map[string]int{"sibling": 1, "producer": 1, "descendant": 1}, map[string]int{winner: 1}, 1, 0)
		assertContentionStatuses(t, state, contentionPending())
		if backoff != 4*time.Second || state.used != state.estimated || state.used == 0 || !run.c.workflowDispatchDraining() {
			t.Fatalf("backoff=%s used=%d estimated=%d draining=%t, want the 4s Retry-After, one estimated charge and a budget drain",
				backoff, state.used, state.estimated, run.c.workflowDispatchDraining())
		}
		assertNoTaskStartedByAgent(t, run.c, "publisher")
		result := assertContentionRun(t, run, RunOutcomePartial, AcceptanceFailed)
		if len(result.Metrics.FailuresByClass) != 0 || result.Stats.AttemptsFailed != 0 {
			t.Fatalf("budget refusal recorded as a failure: failures=%v failed attempts=%d", result.Metrics.FailuresByClass, result.Stats.AttemptsFailed)
		}

		// Restart with the same exhausted limit: the charge survives, every
		// worker is refused at its step again and no provider call is made.
		run.ledger.setReject429(nil)
		exhausted := restartContention(t, run, contentionLastShare)
		if got := exhausted.c.TokensUsed(); got != state.used {
			t.Fatalf("tokens used after restart = %d, want the settled %d", got, state.used)
		}
		runContentionDAG(t, exhausted, tasks)
		exhaustedState := captureContention(t, exhausted)
		assertContentionCounts(t, exhaustedState, map[string]int{"sibling": 2, "producer": 2, "descendant": 2}, map[string]int{winner: 1}, 1, 0)
		assertContentionStatuses(t, exhaustedState, contentionPending())
		if exhaustedState.used != state.used {
			t.Fatalf("tokens used while exhausted = %d, want unchanged %d", exhaustedState.used, state.used)
		}
		assertNoTaskStartedByAgent(t, exhausted.c, "publisher")

		// Restart with a replenished limit: every pending occurrence is
		// dispatched and sent once, and the publisher runs once at the end.
		resumed := restartContention(t, exhausted, contentionReplenished)
		resumeStarted := time.Now()
		if backoff := runContentionDAG(t, resumed, tasks); backoff != 0 {
			t.Fatalf("resumed backoff = %s, want none", backoff)
		}
		final := captureContention(t, resumed)
		wantSends := contentionAll(1)
		wantSends[winner] = 2
		assertContentionCounts(t, final, map[string]int{"sibling": 3, "producer": 3, "descendant": 3, "publisher": 1}, wantSends, 1, 1)
		assertContentionStatuses(t, final, contentionDone())
		resumedResult := assertContentionRun(t, resumed, RunOutcomeCompleted, AcceptancePassed)
		if final.used != controlState.used+state.estimated || len(resumedResult.Metrics.FailuresByClass) != 0 {
			t.Fatalf("recovered tokens=%d failures=%v, want control %d plus the one estimated 429 charge %d and no failure class",
				final.used, resumedResult.Metrics.FailuresByClass, controlState.used, state.estimated)
		}
		t.Logf("last share: control tokens=%d recovered tokens=%d (429 estimate %d) provider resends=0 backoff=%s recovery wall=%s",
			controlState.used, final.used, state.estimated, backoff, time.Since(resumeStarted))
	})

	t.Run("cancellation during 429 backoff survives a restart and a second 429 recovers by backoff", func(t *testing.T) {
		run, tasks, items := startContention(t, "cancelled")
		run.c.SetBudget(0, contentionLastShare)
		run.ledger.setReject429(func(_ string, send int) bool { return send == 1 })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		scheduler := mustNewDAGScheduler(t, run.c, tasks, items, nil)
		done := make(chan error, 1)
		go func() {
			_, err := scheduler.run(ctx)
			done <- err
		}()
		// Cancel once the admitted worker is parked on the shared cooldown and
		// both refused competitors have been handed back to pending.
		run.clock.waitForWaitersOrDone(t, 1, done)
		waitForContention(t, func() bool {
			pending := 0
			for _, item := range run.c.taskTracker.TodoList().Items() {
				if item.Agent != "publisher" && item.Status == TaskPending && len(item.ExecutionReceipts) == 1 {
					pending++
				}
			}
			return pending == 2
		})
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("scheduler.run = %v, want context.Canceled", err)
		}
		if waiters := run.clock.WaiterCount(); waiters != 0 || scheduler.inProgress != 0 {
			t.Fatalf("backoff waiters=%d in_progress=%d, want the cancelled backoff drained", waiters, scheduler.inProgress)
		}
		state := captureContention(t, run)
		winner := contentionWinner(t, state)
		assertContentionCounts(t, state, map[string]int{"sibling": 1, "producer": 1, "descendant": 1}, map[string]int{winner: 1}, 1, 0)
		wantStatuses := contentionPending()
		wantStatuses[winner] = TaskError
		assertContentionStatuses(t, state, wantStatuses)
		cancelled := handoffFaultItem(t, run.c, winner)
		if cancelled.FailureEvent == nil || cancelled.FailureEvent.FailureClass != FailureCancelled || cancelled.Retries != 0 {
			t.Fatalf("%s failure=%#v retries=%d, want a cancelled attempt that consumed no retry", winner, cancelled.FailureEvent, cancelled.Retries)
		}
		assertNoTaskStartedByAgent(t, run.c, "publisher")
		result := assertContentionRun(t, run, RunOutcomePartial, AcceptanceFailed)
		if result.Stats.AttemptsFailed != 1 {
			t.Fatalf("failed attempts = %d, want the one cancelled attempt", result.Stats.AttemptsFailed)
		}

		// Restart with a replenished limit. The cancelled occurrence is reset
		// once; its first resend is rejected again and recovers by backoff.
		resumed := restartContention(t, run, contentionReplenished)
		if got := resumed.c.TokensUsed(); got != state.used {
			t.Fatalf("tokens used after restart = %d, want the settled %d", got, state.used)
		}
		if err := resumed.c.commitTaskResetForRetry(t.Context(), cancelled.ID, "recover cancelled worker", nil); err != nil {
			t.Fatalf("commitTaskResetForRetry(%s): %v", winner, err)
		}
		run.ledger.setReject429(func(agentName string, send int) bool { return agentName == winner && send == 2 })
		resumeStarted := time.Now()
		backoff := runContentionDAG(t, resumed, tasks)
		final := captureContention(t, resumed)
		wantTurns, wantSends := contentionAll(2), contentionAll(1)
		wantTurns["publisher"] = 1
		wantSends[winner] = 3
		assertContentionCounts(t, final, wantTurns, wantSends, 2, 1)
		assertContentionStatuses(t, final, contentionDone())
		recovered := handoffFaultItem(t, resumed.c, winner)
		if recovered.Retries != 1 || len(recovered.ExecutionReceipts) != 2 || !recovered.ExecutionReceipts[1].Succeeded() {
			t.Fatalf("%s retries=%d receipts=%d, want one retry with a failed and a succeeded receipt", winner, recovered.Retries, len(recovered.ExecutionReceipts))
		}
		resumedResult := assertContentionRun(t, resumed, RunOutcomeCompleted, AcceptancePassed)
		if backoff != 4*time.Second || final.used != controlState.used+final.estimated || final.estimated <= state.estimated {
			t.Fatalf("backoff=%s tokens=%d estimated=%d, want the 4s Retry-After and control %d plus two estimated 429 charges",
				backoff, final.used, final.estimated, controlState.used)
		}
		if resumedResult.Stats.AttemptsFailed != 1 || resumedResult.Stats.AttemptsTotal != 5 {
			t.Fatalf("attempts failed/total = %d/%d, want only the cancelled attempt beside four accepted ones", resumedResult.Stats.AttemptsFailed, resumedResult.Stats.AttemptsTotal)
		}
		t.Logf("cancelled: control tokens=%d recovered tokens=%d (429 estimates %d) task retries=%d provider resends=1 backoff=%s recovery wall=%s",
			controlState.used, final.used, final.estimated, recovered.Retries, backoff, time.Since(resumeStarted))
	})

	t.Run("persistent 429 fails one worker after bounded resends and publishes nothing", func(t *testing.T) {
		run, tasks, _ := startContention(t, "persistent")
		run.c.SetBudget(0, contentionReplenished)
		// The producer reaches the provider after its siblings were answered, so
		// only its own resends wait on the shared cooldown.
		run.ledger.sendAfter = map[string]func(map[string]int) bool{"producer": func(sends map[string]int) bool {
			return sends["sibling"] == 1 && sends["descendant"] == 1
		}}
		run.ledger.setReject429(func(agentName string, _ int) bool { return agentName == "producer" })
		backoff := runContentionDAG(t, run, tasks)

		// The producer is sent once and resent the bounded number of times; each
		// rejected send is settled at its estimate. Its siblings finish, and the
		// publisher that needs it is blocked without a provider call.
		state := captureContention(t, run)
		wantSends := map[string]int{"sibling": 1, "producer": defaultProviderRateLimitMaxRetries + 1, "descendant": 1}
		assertContentionCounts(t, state, map[string]int{"sibling": 1, "producer": 1, "descendant": 1}, wantSends, defaultProviderRateLimitMaxRetries+1, 0)
		assertContentionStatuses(t, state, map[string]TaskStatus{"sibling": TaskDone, "producer": TaskError, "descendant": TaskDone, "publisher": TaskBlocked})
		if want := defaultProviderRateLimitMaxRetries * 4 * time.Second; backoff != want {
			t.Fatalf("backoff = %s, want %s (the Retry-After before each bounded resend)", backoff, want)
		}
		failed := handoffFaultItem(t, run.c, "producer")
		failure := failed.FailureEvent
		if failure == nil || failure.FailureClass != FailureExecution || !strings.Contains(failure.Summary, "status_code=429") || !strings.Contains(failure.Summary, "[REDACTED]") {
			t.Fatalf("producer failure = %#v, want an execution failure naming the 429 with its credential redacted", failure)
		}
		assertNoTaskStartedByAgent(t, run.c, "publisher")
		result := assertContentionRun(t, run, RunOutcomePartial, AcceptanceFailed)
		if result.Metrics.FailuresByClass[FailureExecution] < 1 {
			t.Fatalf("failure classes = %v, want the provider rejection counted as execution", result.Metrics.FailuresByClass)
		}

		// Restart once the provider accepts requests again: only the failed
		// producer and the publisher blocked behind it are dispatched.
		run.ledger.setReject429(nil)
		resumed := restartContention(t, run, contentionReplenished)
		if got := resumed.c.TokensUsed(); got != state.used {
			t.Fatalf("tokens used after restart = %d, want the settled %d", got, state.used)
		}
		if err := resumed.c.commitTaskResetForRetry(t.Context(), failed.ID, "recover rate-limited producer", nil); err != nil {
			t.Fatalf("commitTaskResetForRetry(producer): %v", err)
		}
		publisher := handoffFaultItem(t, resumed.c, "publisher")
		if err := resumed.c.CommitTaskTransition(t.Context(), publisher.ID, TaskBlocked, TaskPending, "upstream recovered", "", map[string]any{"reset_for_resume": true}); err != nil {
			t.Fatalf("CommitTaskTransition(publisher): %v", err)
		}
		resumeStarted := time.Now()
		if backoff := runContentionDAG(t, resumed, tasks); backoff != 0 {
			t.Fatalf("resumed backoff = %s, want none", backoff)
		}
		final := captureContention(t, resumed)
		wantSends["producer"]++
		wantSends["publisher"] = 1
		assertContentionCounts(t, final, map[string]int{"sibling": 1, "producer": 2, "descendant": 1, "publisher": 1}, wantSends, defaultProviderRateLimitMaxRetries+1, 1)
		assertContentionStatuses(t, final, contentionDone())
		assertContentionRun(t, resumed, RunOutcomeCompleted, AcceptancePassed)
		if final.used != controlState.used+state.estimated || final.estimated != state.estimated {
			t.Fatalf("recovered tokens=%d estimated=%d, want control %d plus the %d charged for rejected sends", final.used, final.estimated, controlState.used, state.estimated)
		}
		t.Logf("persistent 429: control tokens=%d recovered tokens=%d (429 estimates %d) task retries=%d provider resends=%d backoff=%s recovery wall=%s",
			controlState.used, final.used, state.estimated, handoffFaultItem(t, resumed.c, "producer").Retries, defaultProviderRateLimitMaxRetries, backoff, time.Since(resumeStarted))
	})
}

func waitForContention(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the contention fixture")
		}
		time.Sleep(time.Millisecond)
	}
}

func assertNoTaskStartedByAgent(t *testing.T, c *Coordinator, agentName string) {
	t.Helper()
	item := handoffFaultItem(t, c, agentName)
	if item.Status == TaskDone || len(item.ExecutionReceipts) != 0 || countFaultMatrixTaskEvent(mustReadEvents(t, c.eventStore), item.ID, EventTaskStarted) != 0 {
		t.Fatalf("%s must not have been started or published: status=%s receipts=%d", agentName, item.Status, len(item.ExecutionReceipts))
	}
}
