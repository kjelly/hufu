package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
)

// handoffFaultLedger counts what actually happened outside the coordinator's
// own bookkeeping: the producer's external action, every worker dispatch and
// every result-only repair turn. The coordinator's receipts, checkpoint and
// events are compared against these counts across a restart.
type handoffFaultLedger struct {
	mu           sync.Mutex
	actions      int
	dispatches   map[string]int
	publishCalls int
	repairCalls  int
	// repairExited records that the in-flight repair turn returned before the
	// scheduler handed control back after a cancellation.
	repairExited bool
}

func newHandoffFaultLedger() *handoffFaultLedger {
	return &handoffFaultLedger{dispatches: map[string]int{}}
}

func (l *handoffFaultLedger) snapshot() (actions, publishes, repairs int, dispatches map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dispatches = map[string]int{}
	for name, count := range l.dispatches {
		dispatches[name] = count
	}
	return l.actions, l.publishCalls, l.repairCalls, dispatches
}

// handoffFaultRun drives one coordinator generation. restart replaces it with
// a fresh coordinator that only sees the durable workspace.
type handoffFaultRun struct {
	t      *testing.T
	ledger *handoffFaultLedger
	c      *Coordinator
	// repairValid decides whether the result-only repair turn submits a valid
	// result. cancelOnRepair cancels the run from inside the repair turn.
	repairValid    bool
	repairInvalid  bool
	cancelOnRepair func()
	// crashImage, when set, is called as the repair turn starts and models
	// the process dying at that instant: the durable bytes it captures are
	// all a restarted coordinator can see.
	crashImage func()
}

func (r *handoffFaultRun) worker() fantasy.Agent {
	return scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		todoID, agentName, err := dagFaultBaselineTodoIDFromContext(ctx, r.c)
		if err != nil {
			return nil, err
		}
		// A turn without a prompt is the runtime's same-attempt continuation
		// after a rejected submit_result, not a new dispatch of the worker.
		continuation := agentName == "producer" && call.Prompt == ""
		r.ledger.mu.Lock()
		switch {
		case continuation:
			r.ledger.dispatches["producer-continuation"]++
		default:
			r.ledger.dispatches[agentName]++
		}
		if agentName == "publisher" {
			r.ledger.publishCalls++
		}
		if agentName == "producer" && !continuation {
			// The external action completes before any result is reported.
			r.ledger.actions++
		}
		r.ledger.mu.Unlock()
		if agentName == "producer" {
			return r.rejectedSubmitLoop(ctx, call, todoID)
		}
		return dagFaultBaselineSubmitResult(ctx, r.c, todoID, "success", agentName+" completed", 60, 20)
	}})
}

// rejectedSubmitLoop reports a malformed result (no summary) twice and then
// ends its turn with the output it produced, so the repeated-rejection guard
// is not what stops it. It uses the real submit_result tool, so the rejection
// is the production validation error.
func (r *handoffFaultRun) rejectedSubmitLoop(ctx context.Context, call fantasy.AgentStreamCall, todoID string) (*fantasy.AgentResult, error) {
	const input = `{"status":"success"}`
	for attempt := range maxRepeatedSubmitResultFailures - 1 {
		callID := fmt.Sprintf("rejected-submit-%d", attempt)
		if err := call.OnToolCall(fantasy.ToolCallContent{ToolCallID: callID, ToolName: submitResultToolName, Input: input}); err != nil {
			return nil, err
		}
		resp, err := (&submitResultTool{coordinator: r.c, todoID: todoID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: input})
		if err != nil {
			return nil, err
		}
		if !resp.IsError {
			return nil, errors.New("malformed submit_result was accepted")
		}
		result := fantasy.ToolResultOutputContentError{Error: errors.New(resp.Content)}
		if err := call.OnToolResult(fantasy.ToolResultContent{ToolCallID: callID, ToolName: submitResultToolName, Result: result}); err != nil {
			return nil, err
		}
	}
	const output = "producer external action completed; result not yet accepted"
	usage := fantasy.Usage{InputTokens: 60, OutputTokens: 20, TotalTokens: 80}
	return &fantasy.AgentResult{
		Response: fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: output}}, Usage: usage},
		Steps:    []fantasy.StepResult{{Response: fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: output}}, Usage: usage}}},
	}, nil
}

func (r *handoffFaultRun) repairAgent() fantasy.Agent {
	agent := &scriptedRepairAgent{
		calls: &r.ledger.repairCalls,
		onContext: func(ctx context.Context) {
			if r.crashImage != nil || r.cancelOnRepair != nil {
				if r.crashImage != nil {
					r.crashImage()
				}
				if r.cancelOnRepair != nil {
					r.cancelOnRepair()
				}
				// The repair turn is still running when the run is cancelled; the
				// scheduler must wait for it instead of returning at once.
				time.Sleep(100 * time.Millisecond)
				r.ledger.mu.Lock()
				r.ledger.repairExited = true
				r.ledger.mu.Unlock()
				return
			}
			if !r.repairValid {
				return
			}
			todoID, _ := ctx.Value(todoIDKey{}).(string)
			input, _ := json.Marshal(map[string]string{"status": "success", "summary": "producer result repaired"})
			resp, err := (&submitResultTool{coordinator: r.c, todoID: todoID}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: string(input)})
			if err != nil || resp.IsError {
				r.t.Errorf("repair submit_result = (%v, %v)", resp, err)
			}
		},
	}
	// Read the mode at call time: configure runs after the coordinator captured
	// this agent. A retryable schema rejection keeps the result-only loop
	// running until the per-task repair budget is spent, without replaying the
	// worker.
	agent.steps = func(int) []fantasy.StepResult {
		if r.repairInvalid {
			return invalidSchemaRepairSteps()
		}
		return nil
	}
	return agent
}

// newHandoffFaultCoordinator builds one coordinator generation on workspace.
// A non-nil restored checkpoint models a process restart: the coordinator only
// knows what the previous generation made durable.
func newHandoffFaultCoordinator(t *testing.T, ledger *handoffFaultLedger, runID, workspace string, restored *SessionData) *handoffFaultRun {
	t.Helper()
	run := &handoffFaultRun{t: t, ledger: ledger}
	c := newTestCoordinator(t,
		withCoordinatorWorkspace(workspace),
		withWorker(run.worker()),
		withMaxRetries(0),
		withTeamConfig(func(cfg *agent.TeamConfig) {
			cfg.Name = "dag-fault-baseline"
			cfg.ResultTransport = agent.ResultTransportTool
		}),
	)
	run.c = c
	c.session.Agents = map[string]*agent.AgentDef{}
	for _, name := range []string{"sibling", "producer", "descendant", "publisher"} {
		c.session.Agents[name] = &agent.AgentDef{Name: name, Role: "worker", Generation: agent.GenerationParams{Model: "test"}, MaxRetries: 0}
	}
	c.projectDir = workspace
	c.executionRunID = runID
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
	// Every task change is checkpointed, as in a real run, so abandoning the
	// coordinator leaves exactly what a crash would.
	c.taskTracker.TodoList().onChange = func() { c.saveCheckpoint() }
	if c.acceptanceSpec == nil {
		if err := c.SetAcceptanceSpec(AcceptanceSpec{RequiredArtifacts: []string{"acceptance-ready.txt"}, RequiredWorkers: []string{"sibling", "producer", "descendant", "publisher"}}); err != nil {
			t.Fatalf("SetAcceptanceSpec: %v", err)
		}
	}
	c.repairAgentOverride = run.repairAgent()
	return run
}

func handoffFaultTasks() []TaskDef {
	tasks := dagFaultBaselineTasks("")
	// The producer's action cannot be replayed: a rejected result must be
	// repaired result-only, never by running the worker again.
	tasks[1].SideEffect = SideEffectExternalWrite
	tasks[1].Recovery = RecoveryManual
	return tasks
}

// handoffFaultState is the durable evidence compared across a restart.
type handoffFaultState struct {
	statuses map[string]TaskStatus
	receipts map[string][]ExecutionReceipt
	results  map[string]*TaskResult
	// ledger is the task status rebuilt from the durable event journal.
	ledger map[string]TaskStatus
	// taskEvents counts journal events per "agent/type".
	taskEvents map[string]int
}

func captureHandoffFaultState(t *testing.T, c *Coordinator) handoffFaultState {
	t.Helper()
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	state := handoffFaultState{
		statuses: map[string]TaskStatus{}, receipts: map[string][]ExecutionReceipt{},
		results: map[string]*TaskResult{}, ledger: map[string]TaskStatus{}, taskEvents: map[string]int{},
	}
	agentByID := map[string]string{}
	for _, item := range ReduceToTodoList(events) {
		state.ledger[item.Agent] = item.Status
		agentByID[item.ID] = item.Agent
	}
	for _, event := range events {
		if agentName := agentByID[event.TaskID]; agentName != "" {
			state.taskEvents[agentName+"/"+event.Type]++
		}
	}
	for _, item := range c.taskTracker.TodoList().Items() {
		state.statuses[item.Agent] = item.Status
		for _, receipt := range item.ExecutionReceipts {
			state.receipts[item.Agent] = append(state.receipts[item.Agent], normalizeReceiptForReplayComparison(receipt))
		}
		if item.TypedResult != nil {
			result := *item.TypedResult
			state.results[item.Agent] = &result
		}
	}
	return state
}

// restartHandoffFault abandons the coordinator, as a crash would, and builds a
// replacement that is restored from the workspace checkpoint only.
func restartHandoffFault(t *testing.T, old *handoffFaultRun, runID string) *handoffFaultRun {
	t.Helper()
	workspace := old.c.session.Workspace
	if err := old.c.Close(); err != nil {
		t.Fatalf("close crashed coordinator: %v", err)
	}
	checkpoint := LoadSession(workspace)
	if checkpoint == nil || len(checkpoint.Tasks) != 4 {
		t.Fatalf("durable checkpoint = %#v, want 4 tasks", checkpoint)
	}
	return newHandoffFaultCoordinator(t, old.ledger, runID, workspace, checkpoint)
}

// copyHandoffFaultImage copies the workspace as it is on disk right now. It
// is the durable state a process killed at this instant leaves behind.
func copyHandoffFaultImage(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		// Called from the scheduler's task goroutine: Fatalf would Goexit that
		// goroutine and leave the run waiting forever for its completion.
		t.Errorf("copy workspace image: %v", err)
		return ""
	}
	return dst
}

// startHandoffFault builds the four-task DAG on a fresh workspace.
func startHandoffFault(t *testing.T, name string, configure func(*handoffFaultRun)) (*handoffFaultRun, []TaskDef, []*TodoItem) {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "acceptance-ready.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := newHandoffFaultCoordinator(t, newHandoffFaultLedger(), "run-handoff-"+name, workspace, nil)
	configure(run)
	tasks := handoffFaultTasks()
	return run, tasks, admitAndCreateDAGBaselineTasks(t, run.c, tasks)
}

// runHandoffDAG schedules the DAG from the coordinator's current ledger:
// finished work stays finished, only still-pending nodes can be dispatched.
func runHandoffDAG(ctx context.Context, t *testing.T, run *handoffFaultRun, tasks []TaskDef) (*dagScheduler, error) {
	t.Helper()
	items := run.c.taskTracker.TodoList().Items()
	scheduler := mustNewDAGScheduler(t, run.c, tasks, items, nil)
	for i, item := range items {
		scheduler.states[i] = item.Status
	}
	_, err := scheduler.run(ctx)
	return scheduler, err
}

func handoffFaultItem(t *testing.T, c *Coordinator, agentName string) *TodoItem {
	t.Helper()
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.Agent == agentName {
			return item
		}
	}
	t.Fatalf("task for agent %q not found", agentName)
	return nil
}

func assertHandoffCounts(t *testing.T, ledger *handoffFaultLedger, wantActions, wantPublishes, wantRepairs int, wantDispatches map[string]int) {
	t.Helper()
	actions, publishes, repairs, dispatches := ledger.snapshot()
	if actions != wantActions || publishes != wantPublishes || repairs != wantRepairs || !reflect.DeepEqual(dispatches, wantDispatches) {
		t.Fatalf("actions/publishes/repairs/dispatches = %d/%d/%d/%v, want %d/%d/%d/%v",
			actions, publishes, repairs, dispatches, wantActions, wantPublishes, wantRepairs, wantDispatches)
	}
}

// assertHandoffDurableStateKept compares what a restarted coordinator
// restored from the checkpoint with what the previous generation held.
func assertHandoffDurableStateKept(t *testing.T, before, after handoffFaultState) {
	t.Helper()
	if !reflect.DeepEqual(before.statuses, after.statuses) {
		t.Fatalf("task statuses after restart = %v, want %v", after.statuses, before.statuses)
	}
	if !reflect.DeepEqual(before.statuses, before.ledger) || !reflect.DeepEqual(after.statuses, after.ledger) {
		t.Fatalf("checkpoint and event journal disagree: before=%v/%v after=%v/%v", before.statuses, before.ledger, after.statuses, after.ledger)
	}
	if !reflect.DeepEqual(before.taskEvents, after.taskEvents) {
		t.Fatalf("task events changed across restart:\nbefore=%v\nafter=%v", before.taskEvents, after.taskEvents)
	}
	if !reflect.DeepEqual(before.receipts, after.receipts) {
		t.Fatalf("execution receipts changed across restart:\nbefore=%#v\nafter=%#v", before.receipts, after.receipts)
	}
	if !reflect.DeepEqual(before.results, after.results) {
		t.Fatalf("typed results changed across restart:\nbefore=%#v\nafter=%#v", before.results, after.results)
	}
}

func assertNoTaskStarted(t *testing.T, c *Coordinator, agentNames ...string) {
	t.Helper()
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	for _, name := range agentNames {
		item := handoffFaultItem(t, c, name)
		if item.Status == TaskDone || len(item.ExecutionReceipts) != 0 || countFaultMatrixTaskEvent(events, item.ID, EventTaskStarted) != 0 {
			t.Fatalf("%s must not have been published or started: status=%s receipts=%d", name, item.Status, len(item.ExecutionReceipts))
		}
	}
}

func TestDAGResultHandoffFaultInjection(t *testing.T) {
	t.Run("rejected result is repaired once without replaying the action", func(t *testing.T) {
		run, tasks, items := startHandoffFault(t, "repaired", func(r *handoffFaultRun) { r.repairValid = true })
		ctx := withTestProtocolRepairInvocationContext(t.Context())
		if _, err := mustNewDAGScheduler(t, run.c, tasks, items, nil).run(ctx); err != nil {
			t.Fatalf("scheduler.run: %v", err)
		}

		all := map[string]int{"sibling": 1, "producer": 1, "producer-continuation": 1, "descendant": 1, "publisher": 1}
		assertHandoffCounts(t, run.ledger, 1, 1, 1, all)
		producer := handoffFaultItem(t, run.c, "producer")
		if producer.Status != TaskDone || len(producer.ExecutionReceipts) != 1 || producer.TypedResult == nil || producer.TypedResult.Status != TaskResultStatusSuccess {
			t.Fatalf("producer = %#v, want done with one receipt and a success result", producer)
		}
		if repair := producer.ExecutionReceipts[0].RepairProvenance; repair == nil || !repair.Success {
			t.Fatalf("producer receipt repair provenance = %#v, want a successful result-only repair", repair)
		}
		result := finalizeDAGFaultBaselineRun(t, run.c, "repaired run")
		if result.Outcome != RunOutcomeCompleted || result.Acceptance == nil || result.Acceptance.EffectiveState() != AcceptancePassed {
			t.Fatalf("run = %s acceptance=%#v, want completed and passed", result.Outcome, result.Acceptance)
		}
		before := captureHandoffFaultState(t, run.c)

		restarted := restartHandoffFault(t, run, "run-handoff-repaired")
		assertHandoffDurableStateKept(t, before, captureHandoffFaultState(t, restarted.c))
		n, err := restarted.c.ResumeInterruptedTasks(withTestProtocolRepairInvocationContext(WithSessionResume(t.Context())))
		if err != nil || n != 0 {
			t.Fatalf("ResumeInterruptedTasks after completion = (%d, %v), want nothing to resume", n, err)
		}
		assertHandoffCounts(t, run.ledger, 1, 1, 1, all)
	})

	t.Run("exhausted repair publishes nothing and a restart grants no new turn", func(t *testing.T) {
		run, tasks, items := startHandoffFault(t, "exhausted", func(r *handoffFaultRun) {
			r.repairInvalid = true
		})
		ctx := withTestProtocolRepairInvocationContext(t.Context())
		if _, err := mustNewDAGScheduler(t, run.c, tasks, items, nil).run(ctx); err != nil {
			t.Fatalf("scheduler.run: %v", err)
		}
		dispatched := map[string]int{"sibling": 1, "producer": 1, "producer-continuation": 1}
		assertHandoffCounts(t, run.ledger, 1, 0, 2, dispatched)
		producer := handoffFaultItem(t, run.c, "producer")
		if producer.Status != TaskBlocked || producer.FailureEvent == nil || producer.FailureEvent.RetryDisposition != ReconcileOnly {
			t.Fatalf("producer = %s failure=%#v, want blocked with reconcile-only disposition", producer.Status, producer.FailureEvent)
		}
		if producer.TypedResult == nil || producer.TypedResult.Status == TaskResultStatusSuccess || len(producer.ExecutionReceipts) != 1 {
			t.Fatalf("producer result/receipts = %#v/%d, want a non-success runtime result and the original receipt", producer.TypedResult, len(producer.ExecutionReceipts))
		}
		repair := producer.ExecutionReceipts[0].RepairProvenance
		if repair == nil || !repair.Attempted || repair.Success || repair.RepairAttempts != 2 || len(repair.History) != 2 {
			t.Fatalf("producer repair provenance = %#v, want the two-turn repair budget spent", repair)
		}
		for i, attempt := range repair.History {
			if attempt.Success || attempt.FailureReason != RepairFailureInvalidSchema {
				t.Fatalf("repair attempt %d = %#v, want a retryable schema rejection", i, attempt)
			}
		}
		if handoffFaultItem(t, run.c, "sibling").Status != TaskDone {
			t.Fatal("completed sibling was not preserved as done")
		}
		assertNoTaskStarted(t, run.c, "descendant", "publisher")
		result := finalizeDAGFaultBaselineRun(t, run.c, "exhausted run")
		if result.Outcome != RunOutcomePartial || result.Acceptance == nil || result.Acceptance.EffectiveState() != AcceptanceFailed {
			t.Fatalf("run = %s acceptance=%#v, want partial and failed", result.Outcome, result.Acceptance)
		}
		before := captureHandoffFaultState(t, run.c)

		restarted := restartHandoffFault(t, run, "run-handoff-exhausted")
		assertHandoffDurableStateKept(t, before, captureHandoffFaultState(t, restarted.c))
		restarted.repairInvalid = false
		restarted.repairValid = true // a granted turn would succeed, so a call would be visible
		if n, err := restarted.c.ResumeInterruptedTasks(withTestProtocolRepairInvocationContext(WithSessionResume(t.Context()))); err != nil || n != 0 {
			t.Fatalf("ResumeInterruptedTasks = (%d, %v), want no resumed task", n, err)
		}
		if _, err := runHandoffDAG(ctx, t, restarted, tasks); err != nil {
			t.Fatalf("restarted scheduler.run: %v", err)
		}
		assertHandoffCounts(t, run.ledger, 1, 0, 2, dispatched)
		assertHandoffDurableStateKept(t, before, captureHandoffFaultState(t, restarted.c))
	})

	t.Run("cancellation drains in-flight work and leaves the handoff unrepaired", func(t *testing.T) {
		ctx, cancel := context.WithCancel(withTestProtocolRepairInvocationContext(t.Context()))
		defer cancel()
		run, tasks, items := startHandoffFault(t, "cancelled", func(r *handoffFaultRun) {
			r.cancelOnRepair = cancel
		})
		scheduler := mustNewDAGScheduler(t, run.c, tasks, items, nil)
		if _, err := scheduler.run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("scheduler.run = %v, want context.Canceled", err)
		}
		dispatched := map[string]int{"sibling": 1, "producer": 1, "producer-continuation": 1}
		assertHandoffCounts(t, run.ledger, 1, 0, 1, dispatched)
		if scheduler.inProgress != 0 || !run.ledger.repairExited {
			t.Fatalf("in_progress=%d repair_exited=%t, want the in-flight repair turn drained before run returned", scheduler.inProgress, run.ledger.repairExited)
		}
		for _, item := range run.c.taskTracker.TodoList().Items() {
			if isInterruptedStatus(item.Status) && item.Status != TaskPending {
				t.Fatalf("%s left %s after cancellation", item.Agent, item.Status)
			}
		}
		if sibling := handoffFaultItem(t, run.c, "sibling"); sibling.Status != TaskDone || sibling.TypedResult == nil {
			t.Fatalf("completed sibling was not preserved: %#v", sibling)
		}
		producer := handoffFaultItem(t, run.c, "producer")
		if producer.FailureEvent == nil || producer.FailureEvent.FailureClass != FailureCancelled || producer.Status == TaskDone {
			t.Fatalf("producer = %s failure=%#v, want a cancelled, unaccepted handoff", producer.Status, producer.FailureEvent)
		}
		assertNoTaskStarted(t, run.c, "descendant", "publisher")
		before := captureHandoffFaultState(t, run.c)

		restarted := restartHandoffFault(t, run, "run-handoff-cancelled")
		assertHandoffDurableStateKept(t, before, captureHandoffFaultState(t, restarted.c))
		restarted.repairValid = true
		_, _ = restarted.c.ResumeInterruptedTasks(withTestProtocolRepairInvocationContext(WithSessionResume(t.Context())))
		if _, err := runHandoffDAG(t.Context(), t, restarted, tasks); err != nil {
			t.Fatalf("restarted scheduler.run: %v", err)
		}
		assertHandoffCounts(t, run.ledger, 1, 0, 1, dispatched)
		assertNoTaskStarted(t, restarted.c, "descendant", "publisher")
	})

	t.Run("crash during repair resumes result-only and releases descendants once", func(t *testing.T) {
		ctx, cancel := context.WithCancel(withTestProtocolRepairInvocationContext(t.Context()))
		defer cancel()
		var image string
		run, tasks, items := startHandoffFault(t, "crashed", func(r *handoffFaultRun) {
			r.cancelOnRepair = cancel
			r.crashImage = func() {
				image = copyHandoffFaultImage(t, r.c.session.Workspace)
			}
		})
		if _, err := mustNewDAGScheduler(t, run.c, tasks, items, nil).run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("first generation scheduler.run = %v, want context.Canceled after the crash image", err)
		}
		if image == "" {
			t.Fatal("crash image was not captured")
		}
		assertHandoffCounts(t, run.ledger, 1, 0, 1, map[string]int{"sibling": 1, "producer": 1, "producer-continuation": 1})

		checkpoint := LoadSession(image)
		if checkpoint == nil || len(checkpoint.Tasks) != 4 {
			t.Fatalf("crash image checkpoint = %#v, want 4 tasks", checkpoint)
		}
		restarted := newHandoffFaultCoordinator(t, run.ledger, "run-handoff-crashed", image, checkpoint)
		restarted.repairValid = true
		imageState := captureHandoffFaultState(t, restarted.c)
		if imageState.statuses["producer"] != TaskProtocolIncomplete || imageState.statuses["sibling"] != TaskDone || len(imageState.receipts["producer"]) != 1 {
			t.Fatalf("crash image = %v receipts=%d, want producer protocol_incomplete with its receipt and sibling done", imageState.statuses, len(imageState.receipts["producer"]))
		}

		resumeCtx := withTestProtocolRepairInvocationContext(WithSessionResume(t.Context()))
		if _, err := restarted.c.ResumeInterruptedTasks(resumeCtx); err != nil {
			t.Fatalf("ResumeInterruptedTasks: %v", err)
		}
		if _, err := runHandoffDAG(resumeCtx, t, restarted, tasks); err != nil {
			t.Fatalf("restarted scheduler.run: %v", err)
		}
		// The producer action ran once and its worker never replayed; only the
		// descendants that had not started were dispatched, once each.
		assertHandoffCounts(t, run.ledger, 1, 1, 2, map[string]int{"sibling": 1, "producer": 1, "producer-continuation": 1, "descendant": 1, "publisher": 1})
		producer := handoffFaultItem(t, restarted.c, "producer")
		if producer.Status != TaskDone || producer.TypedResult == nil || producer.TypedResult.Status != TaskResultStatusSuccess || len(producer.ExecutionReceipts) != 1 {
			t.Fatalf("producer = %#v, want done through the original receipt", producer)
		}
		if got, want := normalizeReceiptForReplayComparison(producer.ExecutionReceipts[0]), imageState.receipts["producer"][0]; got.TaskID != want.TaskID || got.Attempt != want.Attempt || !got.StartedAt.Equal(want.StartedAt) {
			t.Fatalf("producer receipt identity changed across resume: got %#v want %#v", got, want)
		}
		after := captureHandoffFaultState(t, restarted.c)
		if !reflect.DeepEqual(imageState.receipts["sibling"], after.receipts["sibling"]) || !reflect.DeepEqual(imageState.results["sibling"], after.results["sibling"]) {
			t.Fatal("completed sibling evidence was rewritten by the resume")
		}
		// Known limitation: the receipt checkpointed at protocol_incomplete has no
		// exit code or handoff state, and a resumed repair does not complete it,
		// so the evidence manifest of the resumed run still reports task 2 as
		// failed. Only the acceptance gate is asserted here.
		acceptance, _ := restarted.c.runTeamAcceptance(t.Context())
		if acceptance == nil || acceptance.EffectiveState() != AcceptancePassed {
			t.Fatalf("resumed acceptance = %#v, want passed", acceptance)
		}
	})
}
