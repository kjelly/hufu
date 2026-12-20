package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/providerproxy"
)

const dagFaultBaselineSecret = "sk-dag-fault-baseline-secret-98765"

type dagFaultBaselineSnapshot struct {
	outcome        RunOutcome
	acceptance     AcceptanceState
	dispatches     map[string]int
	publishCalls   int
	totalTokens    int64
	retries        int
	failureClasses map[TaskFailureClass]int
	recoveryLat    time.Duration
	ledger         []*TodoItem
}

func newDAGFaultBaselineCoordinator(t *testing.T, runID string, worker fantasy.Agent) *Coordinator {
	t.Helper()
	agents := map[string]*agent.AgentDef{
		"sibling":    {Name: "sibling", Role: "worker", Generation: agent.GenerationParams{Model: "test"}, MaxRetries: 0},
		"producer":   {Name: "producer", Role: "worker", Generation: agent.GenerationParams{Model: "test"}, MaxRetries: 0},
		"descendant": {Name: "descendant", Role: "worker", Generation: agent.GenerationParams{Model: "test"}, MaxRetries: 0},
		"publisher":  {Name: "publisher", Role: "worker", Generation: agent.GenerationParams{Model: "test"}, MaxRetries: 0},
	}
	c := newTestCoordinator(
		t,
		withWorker(worker),
		withMaxRetries(0),
		withTeamConfig(func(cfg *agent.TeamConfig) {
			cfg.Name = "dag-fault-baseline"
			cfg.ResultTransport = agent.ResultTransportTool
		}),
	)
	c.session.Agents = agents
	c.projectDir = c.session.Workspace
	c.executionRunID = runID
	c.SetSessionData(NewSession())
	c.initEventStore()
	if c.eventStore == nil {
		t.Fatal("event store was not initialized")
	}
	c.initTaskJournal()
	c.taskCache = newDefaultTaskCache(taskCacheDependenciesFor(c))
	if err := c.SetAcceptanceSpec(AcceptanceSpec{
		RequiredArtifacts: []string{"acceptance-ready.txt"},
		RequiredWorkers:   []string{"sibling", "producer", "descendant", "publisher"},
	}); err != nil {
		t.Fatalf("SetAcceptanceSpec: %v", err)
	}
	return c
}

func dagFaultBaselineTasks(producerVerify string) []TaskDef {
	execContract := ExecutionContract{RequiresResult: true}
	return []TaskDef{
		{
			Agent:      "sibling",
			Goal:       "goal-sibling: produce independent sibling output",
			SideEffect: SideEffectNone,
			Recovery:   RecoveryRetry,
			Execution:  execContract,
		},
		{
			Agent:      "producer",
			Goal:       "goal-producer: produce primary upstream output",
			Verify:     producerVerify,
			SideEffect: SideEffectNone,
			Recovery:   RecoveryRetry,
			Execution:  execContract,
		},
		{
			Agent:      "descendant",
			Goal:       "goal-descendant: transform producer output",
			DependsOn:  []int{1},
			SideEffect: SideEffectNone,
			Recovery:   RecoveryRetry,
			Execution:  execContract,
		},
		{
			Agent:      "publisher",
			Goal:       "goal-publisher: publish verified bundle",
			DependsOn:  []int{0, 2},
			SideEffect: SideEffectNone,
			Recovery:   RecoveryRetry,
			Execution:  execContract,
		},
	}
}

func dagFaultBaselineTodoIDFromContext(ctx context.Context, c *Coordinator) (string, string, error) {
	todoID, _ := ctx.Value(todoIDKey{}).(string)
	if todoID == "" {
		return "", "", fmt.Errorf("missing todoIDKey in worker context")
	}
	item := c.todoItemByID(todoID)
	if item == nil {
		return "", "", fmt.Errorf("todo %q not found", todoID)
	}
	return item.ID, item.Agent, nil
}

func dagFaultBaselineSubmitResult(ctx context.Context, c *Coordinator, todoID, status, summary string, inTok, outTok int64) (*fantasy.AgentResult, error) {
	input, err := json.Marshal(map[string]string{
		"status":  status,
		"summary": summary,
	})
	if err != nil {
		return nil, err
	}
	resp, err := (&submitResultTool{coordinator: c, todoID: todoID}).Run(ctx, fantasy.ToolCall{Input: string(input)})
	if err != nil {
		return nil, err
	}
	if resp.IsError {
		return nil, fmt.Errorf("submit_result rejected: %s", resp.Content)
	}
	usage := fantasy.Usage{
		InputTokens:  inTok,
		OutputTokens: outTok,
		TotalTokens:  inTok + outTok,
	}
	return &fantasy.AgentResult{
		Response: fantasy.Response{
			Content: fantasy.ResponseContent{fantasy.TextContent{Text: summary}},
			Usage:   usage,
		},
		Steps: []fantasy.StepResult{{
			Response: fantasy.Response{
				Content: fantasy.ResponseContent{fantasy.TextContent{Text: summary}},
				Usage:   usage,
			},
		}},
	}, nil
}

func admitAndCreateDAGBaselineTasks(t *testing.T, c *Coordinator, tasks []TaskDef) []*TodoItem {
	t.Helper()
	ids := c.taskTracker.TodoList().ReserveIDs(len(tasks))
	specs := make([]TodoSpec, len(tasks))
	for i, task := range tasks {
		spec := TodoSpec{
			Agent:      task.Agent,
			Desc:       task.Goal,
			Goal:       task.Goal,
			Model:      "test",
			Verify:     task.Verify,
			SideEffect: task.SideEffect,
			Recovery:   task.Recovery,
			Execution:  task.Execution,
			MaxRetries: 0,
			DependsOn:  schedulerPredecessorIDs(task.DependsOn, ids, i),
		}
		specs[i] = spec
		projection, err := taskOccurrenceProjectionFromSpec(spec, ids[i])
		if err != nil {
			t.Fatalf("taskOccurrenceProjectionFromSpec(%s): %v", ids[i], err)
		}
		if _, err := c.admitTaskOccurrence(t.Context(), projection, ids[i], 1); err != nil {
			t.Fatalf("admitTaskOccurrence(%s): %v", ids[i], err)
		}
	}
	items, err := c.CommitTaskCreationResolved(t.Context(), specs, ids)
	if err != nil {
		t.Fatalf("CommitTaskCreationResolved: %v", err)
	}
	return items
}

func finalizeDAGFaultBaselineRun(t *testing.T, c *Coordinator, response string) *RunResult {
	t.Helper()
	acceptance, _ := c.runTeamAcceptance(t.Context())
	items := c.taskTracker.TodoList().Items()
	unresolved := UnresolvedTaskReferences(items)
	outcome := RunOutcomeCompleted
	if len(unresolved) > 0 || (acceptance != nil && acceptance.EffectiveState() == AcceptanceFailed) {
		outcome = RunOutcomePartial
	}
	result := &RunResult{
		RunID:           c.executionRunID,
		Outcome:         outcome,
		GoalSatisfied:   outcome == RunOutcomeCompleted,
		Response:        response,
		UnresolvedTasks: unresolved,
		Stats:           SummarizeRunStats(items),
		Metrics:         c.Metrics(),
		Acceptance:      acceptance,
	}
	finalized := c.FinalizeRun(t.Context(), result, acceptance)
	c.saveCheckpoint()
	return finalized
}

func sumObservedTokensFromEvents(events []RunEvent) int64 {
	projector := NewExecutionEventProjector()
	for _, ev := range events {
		projector.Add(ev)
	}
	var total int64
	for _, row := range projector.Rows() {
		total += int64(row.Usage.TotalTokens)
	}
	return total
}

func assertNoSecretLeakInBaseline(t *testing.T, c *Coordinator, runResult *RunResult) {
	t.Helper()
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	rawEvents, err := json.Marshal(events)
	if err != nil {
		t.Fatalf("marshal events: %v", err)
	}
	if strings.Contains(string(rawEvents), dagFaultBaselineSecret) {
		t.Fatalf("raw secret leaked into durable events: %s", string(rawEvents))
	}

	projector := NewExecutionEventProjector()
	for _, ev := range events {
		projector.Add(ev)
	}
	rawRows, err := json.Marshal(projector.Rows())
	if err != nil {
		t.Fatalf("marshal projected rows: %v", err)
	}
	if strings.Contains(string(rawRows), dagFaultBaselineSecret) {
		t.Fatalf("raw secret leaked into projected execution rows: %s", string(rawRows))
	}

	checkpoint, exists, err := LoadSessionReadOnly(c.session.Workspace)
	if err != nil || !exists {
		t.Fatalf("LoadSessionReadOnly = (%#v, %t, %v), want durable checkpoint", checkpoint, exists, err)
	}
	rawCheckpoint, err := json.Marshal(checkpoint)
	if err != nil {
		t.Fatalf("marshal checkpoint: %v", err)
	}
	if strings.Contains(string(rawCheckpoint), dagFaultBaselineSecret) {
		t.Fatalf("raw secret leaked into durable checkpoint: %s", string(rawCheckpoint))
	}

	rawResult, err := json.Marshal(runResult)
	if err != nil {
		t.Fatalf("marshal runResult: %v", err)
	}
	if strings.Contains(string(rawResult), dagFaultBaselineSecret) {
		t.Fatalf("raw secret leaked into RunResult: %s", string(rawResult))
	}

	for _, item := range c.taskTracker.TodoList().Items() {
		if item.FailureEvent != nil && strings.Contains(item.FailureEvent.Summary, dagFaultBaselineSecret) {
			t.Fatalf("raw secret leaked into FailureEvent.Summary for %s: %s", item.Agent, item.FailureEvent.Summary)
		}
	}

	if !strings.Contains(string(rawEvents), "[REDACTED]") && !strings.Contains(string(rawCheckpoint), "[REDACTED]") {
		t.Fatalf("expected secret redaction marker [REDACTED] in durable state; events=%s", string(rawEvents))
	}
}

func assertRecoveredMatchesControl(t *testing.T, control, recovered dagFaultBaselineSnapshot, items []*TodoItem) {
	t.Helper()
	if len(recovered.ledger) != len(control.ledger) {
		t.Fatalf("replayed ledger length = %d, want %d", len(recovered.ledger), len(control.ledger))
	}
	for i := range control.ledger {
		ctrl := control.ledger[i]
		rec := recovered.ledger[i]
		if ctrl == nil || rec == nil {
			t.Fatalf("ledger item %d nil: control=%v recovered=%v", i, ctrl, rec)
		}
		if rec.Agent != ctrl.Agent || rec.Status != TaskDone || ctrl.Status != TaskDone {
			t.Fatalf("ledger[%d] = (%s,%s), control = (%s,%s)", i, rec.Agent, rec.Status, ctrl.Agent, ctrl.Status)
		}
		if rec.TypedResult == nil || ctrl.TypedResult == nil {
			t.Fatalf("ledger[%d] missing TypedResult: recovered=%#v control=%#v", i, rec.TypedResult, ctrl.TypedResult)
		}
		if rec.TypedResult.Status != ctrl.TypedResult.Status || rec.TypedResult.Summary != ctrl.TypedResult.Summary {
			t.Fatalf("ledger[%d] TypedResult = %#v, want %#v", i, rec.TypedResult, ctrl.TypedResult)
		}
		current := todoItemByID(items, rec.ID)
		if current == nil || len(current.ExecutionReceipts) == 0 {
			t.Fatalf("item %s missing ExecutionReceipts: %#v", rec.Agent, current)
		}
	}
}

func runDAGFaultBaselineControl(t *testing.T) dagFaultBaselineSnapshot {
	t.Helper()
	var mu sync.Mutex
	dispatches := make(map[string]int)
	publishCalls := 0

	var c *Coordinator
	worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		todoID, agentName, err := dagFaultBaselineTodoIDFromContext(ctx, c)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		dispatches[agentName]++
		if agentName == "publisher" {
			publishCalls++
		}
		mu.Unlock()
		return dagFaultBaselineSubmitResult(ctx, c, todoID, "success", agentName+" completed", 60, 20)
	}})

	c = newDAGFaultBaselineCoordinator(t, "run-dag-baseline-control", worker)
	if err := os.WriteFile(filepath.Join(c.session.Workspace, "acceptance-ready.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tasks := dagFaultBaselineTasks("")
	items := admitAndCreateDAGBaselineTasks(t, c, tasks)
	scheduler := mustNewDAGScheduler(t, c, tasks, items, nil)
	if _, err := scheduler.run(t.Context()); err != nil {
		t.Fatalf("control scheduler.run: %v", err)
	}
	result := finalizeDAGFaultBaselineRun(t, c, "control completed")
	if result.Outcome != RunOutcomeCompleted {
		t.Fatalf("control outcome = %s (stop_reason=%s reason=%q warnings=%v acceptance=%#v), want completed", result.Outcome, result.StopReason, result.Reason, result.Warnings, result.Acceptance)
	}
	if result.Acceptance == nil || result.Acceptance.EffectiveState() != AcceptancePassed {
		t.Fatalf("control acceptance = %#v, want passed", result.Acceptance)
	}
	for _, name := range []string{"sibling", "producer", "descendant", "publisher"} {
		if dispatches[name] != 1 {
			t.Fatalf("control dispatches[%s] = %d, want 1", name, dispatches[name])
		}
	}
	if publishCalls != 1 {
		t.Fatalf("control publishCalls = %d, want 1", publishCalls)
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	return dagFaultBaselineSnapshot{
		outcome:        result.Outcome,
		acceptance:     result.Acceptance.EffectiveState(),
		dispatches:     dispatches,
		publishCalls:   publishCalls,
		totalTokens:    sumObservedTokensFromEvents(events),
		retries:        result.Stats.AttemptsFailed,
		failureClasses: result.Metrics.FailuresByClass,
		ledger:         ReduceToTodoList(events),
	}
}

func TestDAGFaultBaselineDependencyAndAcceptanceRecovery(t *testing.T) {
	control := runDAGFaultBaselineControl(t)

	for _, scenario := range []struct {
		name           string
		producerVerify string
		wantClass      TaskFailureClass
		setupFault     func(*testing.T, *Coordinator)
		injectFix      func(*testing.T, *Coordinator)
	}{
		{
			name:      "dependency_failure",
			wantClass: FailureExecution,
			setupFault: func(t *testing.T, c *Coordinator) {
				if err := os.WriteFile(filepath.Join(c.session.Workspace, "acceptance-ready.txt"), []byte("ok\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			injectFix: func(*testing.T, *Coordinator) {},
		},
		{
			name:           "acceptance_rejection",
			producerVerify: fmt.Sprintf(`test -f producer-ready.txt || printf 'api_key="%s"\n' >&2 && test -f producer-ready.txt`, dagFaultBaselineSecret),
			wantClass:      FailureVerify,
			setupFault:     func(*testing.T, *Coordinator) {},
			injectFix: func(t *testing.T, c *Coordinator) {
				if err := os.WriteFile(filepath.Join(c.session.Workspace, "producer-ready.txt"), []byte("ready\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(c.session.Workspace, "acceptance-ready.txt"), []byte("ok\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var mu sync.Mutex
			dispatches := make(map[string]int)
			publishCalls := 0
			faultActive := true

			var c *Coordinator
			worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				todoID, agentName, err := dagFaultBaselineTodoIDFromContext(ctx, c)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				dispatches[agentName]++
				if agentName == "publisher" {
					publishCalls++
				}
				injectingDependencyFailure := scenario.name == "dependency_failure" && agentName == "producer" && faultActive
				mu.Unlock()

				if injectingDependencyFailure {
					usage := fantasy.Usage{InputTokens: 60, OutputTokens: 25, TotalTokens: 85}
					return &fantasy.AgentResult{
						Response: fantasy.Response{Usage: usage},
						Steps:    []fantasy.StepResult{{Response: fantasy.Response{Usage: usage}}},
					}, fmt.Errorf(`producer failed: api_key="%s"`, dagFaultBaselineSecret)
				}
				return dagFaultBaselineSubmitResult(ctx, c, todoID, "success", agentName+" completed", 60, 20)
			}})

			c = newDAGFaultBaselineCoordinator(t, "run-dag-baseline-"+scenario.name, worker)
			scenario.setupFault(t, c)
			tasks := dagFaultBaselineTasks(scenario.producerVerify)
			items := admitAndCreateDAGBaselineTasks(t, c, tasks)

			// Phase 1: Fault injection run.
			faultScheduler := mustNewDAGScheduler(t, c, tasks, items, nil)
			if _, err := faultScheduler.run(t.Context()); err != nil {
				t.Fatalf("fault scheduler.run: %v", err)
			}
			faultResult := finalizeDAGFaultBaselineRun(t, c, "fault phase partial")
			faultEnded := time.Now()

			if faultResult.Outcome != RunOutcomePartial {
				t.Fatalf("fault outcome = %s, want partial", faultResult.Outcome)
			}
			if faultResult.Acceptance == nil || faultResult.Acceptance.EffectiveState() != AcceptanceFailed {
				t.Fatalf("fault acceptance = %#v, want failed", faultResult.Acceptance)
			}
			if publishCalls != 0 || dispatches["descendant"] != 0 || dispatches["publisher"] != 0 {
				t.Fatalf("premature downstream dispatch: dispatches=%v publishCalls=%d", dispatches, publishCalls)
			}
			if dispatches["sibling"] != 1 || dispatches["producer"] != 1 {
				t.Fatalf("unexpected pre-recovery dispatches=%v", dispatches)
			}

			curItems := c.taskTracker.TodoList().Items()
			siblingBefore := curItems[0]
			producerBefore := curItems[1]
			descendantBefore := curItems[2]
			publisherBefore := curItems[3]
			if siblingBefore.Status != TaskDone || siblingBefore.TypedResult == nil || len(siblingBefore.ExecutionReceipts) != 1 {
				t.Fatalf("sibling not preserved cleanly: %#v", siblingBefore)
			}
			origSiblingReceipt := siblingBefore.ExecutionReceipts[0]
			origSiblingResult := *siblingBefore.TypedResult

			if producerBefore.Status != TaskError || producerBefore.FailureEvent == nil || producerBefore.FailureEvent.FailureClass != scenario.wantClass {
				t.Fatalf("producer failure = %#v, want class %s", producerBefore, scenario.wantClass)
			}
			if scenario.wantClass == FailureVerify && (producerBefore.VerifyResult == nil || producerBefore.VerifyResult.ExitCode == 0) {
				t.Fatalf("producer verify result = %#v, want non-zero verifier failure", producerBefore.VerifyResult)
			}
			if descendantBefore.Status != TaskBlocked || publisherBefore.Status != TaskBlocked {
				t.Fatalf("descendants = (%s, %s), want both blocked", descendantBefore.Status, publisherBefore.Status)
			}
			if faultResult.Metrics.FailuresByClass[scenario.wantClass] < 1 {
				t.Fatalf("FailuresByClass = %#v, want %s >= 1", faultResult.Metrics.FailuresByClass, scenario.wantClass)
			}
			assertNoSecretLeakInBaseline(t, c, faultResult)

			// Phase 2: Recovery on the same workspace and durable occurrence lineage.
			mu.Lock()
			faultActive = false
			mu.Unlock()
			scenario.injectFix(t, c)

			if err := c.commitTaskResetForRetry(t.Context(), producerBefore.ID, "recover failed producer", nil); err != nil {
				t.Fatalf("commitTaskResetForRetry(producer): %v", err)
			}
			for _, blockedID := range []string{descendantBefore.ID, publisherBefore.ID} {
				if err := c.CommitTaskTransition(t.Context(), blockedID, TaskBlocked, TaskPending, "upstream recovered", "", map[string]any{"reset_for_resume": true}); err != nil {
					t.Fatalf("CommitTaskTransition(%s): %v", blockedID, err)
				}
			}

			recoveryItems := c.taskTracker.TodoList().Items()
			recoveryScheduler := mustNewDAGScheduler(t, c, tasks, recoveryItems, nil)
			recoveryScheduler.states[0] = TaskDone // sibling remains completed and must not re-dispatch
			if _, err := recoveryScheduler.run(t.Context()); err != nil {
				t.Fatalf("recovery scheduler.run: %v", err)
			}
			// Allow a fresh finalization and evidence manifest on the same run lineage.
			c.lastEvidenceManifestMu.Lock()
			c.lastEvidenceManifest = nil
			c.lastEvidenceManifestMu.Unlock()
			c.terminalLifecycleMu.Lock()
			c.terminalLifecycleState = terminalLifecycleOpen
			c.terminalLifecycleCandidate = nil
			c.terminalLifecycleMu.Unlock()

			recoveredResult := finalizeDAGFaultBaselineRun(t, c, "recovered run completed")
			recoveryLatency := time.Since(faultEnded)

			if recoveredResult.Outcome != RunOutcomeCompleted {
				t.Fatalf("recovered outcome = %s (stop_reason=%s reason=%q warnings=%v acceptance=%#v), want completed", recoveredResult.Outcome, recoveredResult.StopReason, recoveredResult.Reason, recoveredResult.Warnings, recoveredResult.Acceptance)
			}
			if recoveredResult.Acceptance == nil || recoveredResult.Acceptance.EffectiveState() != AcceptancePassed {
				t.Fatalf("recovered acceptance = %#v, want passed", recoveredResult.Acceptance)
			}
			if dispatches["sibling"] != 1 || dispatches["producer"] != 2 || dispatches["descendant"] != 1 || dispatches["publisher"] != 1 || publishCalls != 1 {
				t.Fatalf("recovered dispatch counts = %v publishCalls=%d, want sibling=1 producer=2 descendant=1 publisher=1 publishCalls=1", dispatches, publishCalls)
			}

			finalItems := c.taskTracker.TodoList().Items()
			if len(finalItems[0].ExecutionReceipts) != 1 || !reflect.DeepEqual(finalItems[0].ExecutionReceipts[0], origSiblingReceipt) {
				t.Fatalf("sibling receipt mutated across recovery: got %#v, want %#v", finalItems[0].ExecutionReceipts, origSiblingReceipt)
			}
			if finalItems[0].TypedResult == nil || !reflect.DeepEqual(*finalItems[0].TypedResult, origSiblingResult) {
				t.Fatalf("sibling TypedResult mutated across recovery: got %#v, want %#v", finalItems[0].TypedResult, origSiblingResult)
			}
			if finalItems[1].Retries != 1 || len(finalItems[1].ExecutionReceipts) < 2 {
				t.Fatalf("producer retries/receipts = retries=%d receipts=%d, want retries=1 receipts>=2", finalItems[1].Retries, len(finalItems[1].ExecutionReceipts))
			}

			events, err := c.eventStore.ReadEvents()
			if err != nil {
				t.Fatalf("ReadEvents after recovery: %v", err)
			}
			recovered := dagFaultBaselineSnapshot{
				outcome:        recoveredResult.Outcome,
				acceptance:     recoveredResult.Acceptance.EffectiveState(),
				dispatches:     dispatches,
				publishCalls:   publishCalls,
				totalTokens:    sumObservedTokensFromEvents(events),
				retries:        finalItems[1].Retries,
				failureClasses: recoveredResult.Metrics.FailuresByClass,
				recoveryLat:    recoveryLatency,
				ledger:         ReduceToTodoList(events),
			}
			assertRecoveredMatchesControl(t, control, recovered, finalItems)
			if recovered.totalTokens <= control.totalTokens {
				t.Fatalf("recovered total tokens = %d, want > control %d", recovered.totalTokens, control.totalTokens)
			}
			if recovered.retries < 1 || recovered.recoveryLat < 0 {
				t.Fatalf("unexpected recovery telemetry: retries=%d latency=%s", recovered.retries, recovered.recoveryLat)
			}
			if recovered.failureClasses[scenario.wantClass] < 1 {
				t.Fatalf("recovered failureClasses = %#v, want %s >= 1", recovered.failureClasses, scenario.wantClass)
			}
			assertNoSecretLeakInBaseline(t, c, recoveredResult)
		})
	}
}

func TestDAGFaultBaselineLiveModelOptIn(t *testing.T) {
	if os.Getenv("HUFU_LIVE_FAULT_BASELINE") != "1" {
		t.Skip("offline by default; set HUFU_LIVE_FAULT_BASELINE=1 to opt in to live model verification")
	}
	model := strings.TrimSpace(os.Getenv("HUFU_LIVE_FAULT_BASELINE_MODEL"))
	if model == "" {
		t.Fatal("HUFU_LIVE_FAULT_BASELINE=1 requires HUFU_LIVE_FAULT_BASELINE_MODEL to be set")
	}
	baseURL := strings.TrimSpace(os.Getenv("HUFU_LIVE_FAULT_BASELINE_BASE_URL"))
	if baseURL == "" {
		baseURL = "http://127.0.0.1:11434/v1"
	}
	apiKey := strings.TrimSpace(os.Getenv("HUFU_LIVE_FAULT_BASELINE_API_KEY"))

	session, err := LoadTeam(filepath.Join("..", "..", "evals", "dag-fault-baseline", "team"), nil, nil, nil)
	if err != nil {
		t.Fatalf("LoadTeam: %v", err)
	}
	session.Workspace = t.TempDir()
	if err := os.WriteFile(filepath.Join(session.Workspace, "acceptance-ready.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatalf("write acceptance-ready.txt: %v", err)
	}
	for _, agentDef := range session.Agents {
		if agentDef != nil {
			agentDef.Generation.Model = model
		}
	}

	c, err := NewCoordinator(
		session, baseURL, apiKey,
		nil, nil, RoleModels{},
		1, false, false, false,
		nil, nil, nil,
		false, "", false, false,
		nil, false, false,
		WithProviderBoundaryFactory(func(ctx context.Context, _ string, cfg providerproxy.Config) (providerproxy.Boundary, error) {
			return providerproxy.StartInProcess(ctx, cfg)
		}),
	)
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	defer func() { _ = c.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	if _, err := c.Run(ctx, "Run the 4-node DAG baseline (sibling, producer, descendant, publisher) and publish the outputs."); err != nil {
		t.Fatalf("Coordinator.Run: %v", err)
	}
	res := c.LastRunResult()
	if res == nil {
		t.Fatal("LastRunResult = nil, want non-nil RunResult")
	}
	if res.Outcome != RunOutcomeCompleted {
		t.Fatalf("outcome = %s (stop_reason=%s reason=%q warnings=%v), want completed", res.Outcome, res.StopReason, res.Reason, res.Warnings)
	}
	if res.Acceptance == nil || res.Acceptance.EffectiveState() != AcceptancePassed {
		t.Fatalf("acceptance = %#v, want passed", res.Acceptance)
	}
	if res.Stats.TasksDone != 4 {
		t.Fatalf("TasksDone = %d, want 4", res.Stats.TasksDone)
	}
	store, err := OpenEventStoreReadOnly(session.Workspace)
	if err != nil {
		t.Fatalf("OpenEventStoreReadOnly: %v", err)
	}
	defer func() { _ = store.Close() }()
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if tokens := sumObservedTokensFromEvents(events); tokens <= 0 {
		t.Fatalf("observed tokens = %d, want > 0", tokens)
	}
}
