package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
)

// writeWorksetManifest stores raw manifest content at manifest.json in the
// workspace and returns its path.
func writeWorksetManifest(t *testing.T, workspace string, content string) string {
	t.Helper()
	path := filepath.Join(workspace, "manifest.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorksetBudgetStopResumesPendingOccurrences(t *testing.T) {
	// Serial on purpose: each case runs a full coordinator under a fixed
	// 20s fixture deadline, which parallel cases under -race overran on CI.
	for _, tc := range []struct {
		name        string
		pauseError  error
		resumeError error
		maxRetries  int
	}{
		{"unstarted leaves", nil, nil, 0},
		{"quota wait and concurrent queue", errProviderRecoveryWallClock, nil, 0},
		{"retryable failure and concurrent queue", errors.New("read-only work failed transiently"), nil, 0},
		{"remaining retry budget", errors.New("read-only work failed transiently"), errors.New("second independent worker failure"), 1},
		{"repeated failure fingerprint", errors.New("read-only work failed transiently"), errors.New("read-only work failed transiently"), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testWorksetBudgetStopResumesPendingOccurrences(t, tc.pauseError, tc.resumeError, tc.maxRetries, false)
		})
	}
}

func TestWorksetTokenExhaustionResumesPendingOccurrences(t *testing.T) {
	testWorksetBudgetStopResumesPendingOccurrences(t, nil, nil, 0, true)
}

func testWorksetBudgetStopResumesPendingOccurrences(t *testing.T, pauseError, resumeError error, maxRetries int, exhaustTokens bool) {
	t.Helper()
	const concurrency, leafCount = 3, 7
	c, store := newDrainedWorkflow(t, concurrency, true)
	if maxRetries > 0 {
		c.session.Agents["worker"].MaxRetries = maxRetries
	}
	c.wrapUp.Store(0)
	c.reportStatus = func(StatusEvent) {}
	c.sessionTime = time.Now().Add(-2 * time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	manifest := WorksetManifest{SchemaVersion: WorksetSchemaVersion}
	for i := range leafCount {
		key := fmt.Sprint(i + 1)
		manifest.Items = append(manifest.Items, WorksetItem{Key: key, Bindings: map[string]string{"key": key}})
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeWorksetManifest(t, c.session.Workspace, string(data))
	var paused atomic.Bool
	exhaust := func() {
		if exhaustTokens {
			c.SetBudget(0, 1)
			c.addTokens(1)
			return
		}
		c.SetBudget(1, 0)
	}
	first := concurrentWorksetTestWorker(concurrency, exhaust, func(ctx context.Context) error {
		if exhaustTokens {
			return nil
		}
		model, _ := ctx.Value(modelKey{}).(string)
		if !c.ownsWorksetQuotaDrain(ctx, model) || c.hasProviderRecoveryBudget() {
			return errors.New("already dispatched worker lost its exact workset drain admission")
		}
		if pauseError != nil && paused.CompareAndSwap(false, true) {
			return pauseError
		}
		return nil
	})
	c.workerAgentOverride = first
	_, err = c.ExecuteTasks(ctx, []TaskDef{{
		Agent: "worker", ID: "verify", ContractID: "verify", Goal: "verify inputs", Phase: PhaseVerify,
		SideEffect: SideEffectNone, Recovery: RecoveryRetry,
		FanOut: &FanOutSpec{Source: "manifest.json", GoalTemplate: "verify inputs {key}"},
	}})
	if err != nil || first.Calls() != concurrency {
		t.Fatalf("budgeted workset executed %d leaves: %v", first.Calls(), err)
	}
	if _, ok := c.finalizeWorkflowWrapUp(ctx); !ok || c.LastRunResult().StopReason != StopReasonBudgetExceeded {
		t.Fatal("budget did not seal an unfinished workflow")
	}
	c.FinalizeRun(ctx, c.LastRunResult(), nil)
	before := mustReadEvents(t, store)
	sealed := ReduceToSessionData(before)
	if sealed.WorkflowState != PhaseVerify || len(sealed.Tasks) != leafCount+1 || sealed.RunResult.Outcome != RunOutcomePartial {
		t.Fatalf("sealed budget outcome=%+v phase=%s tasks=%d", sealed.RunResult, sealed.WorkflowState, len(sealed.Tasks))
	}
	var pending []*TodoItem
	var pausedLeaf *TodoItem
	for _, item := range sealed.Tasks[1:] {
		if item.Status == TaskPending {
			pending = append(pending, item)
		} else if item.Status == TaskPaused && pauseError != nil && pausedLeaf == nil {
			pausedLeaf = item
		} else if item.Status != TaskDone {
			t.Fatalf("budget terminalized unstarted task %s as %s", item.ID, item.Status)
		}
	}
	if len(pending) != leafCount-concurrency {
		t.Fatalf("budget left %d pending leaves, want %d", len(pending), leafCount-concurrency)
	}
	if pauseError != nil {
		if pausedLeaf == nil || pausedLeaf.ExecutionReceipt == nil || pausedLeaf.ExecutionReceipt.Succeeded() {
			t.Fatal("paused work did not retain a failed attempt receipt")
		}
		if resumeError != nil {
			testFailedWorksetRetryStaysTerminal(t, ctx, c, before, pausedLeaf, pauseError, resumeError)
		} else {
			testMixedWorksetSecondCutoff(t, ctx, c, before, pausedLeaf, pending)
		}
		return
	}
	rejected, idleWorker := resumeWorksetTestCoordinator(t, c, ReduceToSessionData(before), concurrency, "rejected-workset-resume")
	brokenList := rejected.taskTracker.TodoList()
	brokenList.mu.Lock()
	for _, item := range brokenList.items {
		if item.ID == pending[len(pending)-1].ID {
			item.Goal += " (changed after original admission)"
		}
	}
	brokenList.mu.Unlock()
	if _, stopped, resumeErr := rejected.resumeInvocationTasks(WithSessionResume(ctx), "review workset", false); !stopped || !errors.Is(resumeErr, errCoordinatorFatal) || idleWorker.Calls() != 0 {
		t.Fatalf("invalid final queue admission reached model boundary: stopped=%t calls=%d err=%v", stopped, idleWorker.Calls(), resumeErr)
	}
	for _, item := range pending {
		if current := todoByID(t, rejected, item.ID); current.Status != TaskPending || current.OccurrenceRevision != item.OccurrenceRevision {
			t.Fatalf("refused resume mutated queued occurrence %s", item.ID)
		}
	}
	resumed, worker := resumeWorksetTestCoordinator(t, c, ReduceToSessionData(before), concurrency, "resumed-workset")
	if count, resumeErr := resumed.ResumeInterruptedTasks(WithSessionResume(ctx)); resumeErr != nil || count != len(pending) || worker.Calls() != len(pending) {
		t.Fatalf("resume counted %d leaves, model called %d times: %v", count, worker.Calls(), resumeErr)
	}
	for _, item := range sealed.Tasks {
		current := todoByID(t, resumed, item.ID)
		if current.Status != TaskDone || (item.Status == TaskDone && !sameCanonicalEvidence(current.ExecutionReceipt, item.ExecutionReceipt)) {
			t.Fatalf("resume changed accepted evidence or left task %s unfinished: %s", item.ID, current.Status)
		}
	}
	after := mustReadEvents(t, resumed.eventStore)
	originalEvents := make(map[string]bool, len(before))
	for _, event := range before {
		originalEvents[event.ID] = true
	}
	for _, event := range after {
		if originalEvents[event.ID] {
			continue
		}
		if event.Type == string(EventTaskCreated) || event.Type == agent.EventDecisionAdmitted {
			t.Fatalf("resume appended %s for task %s attempt %d in run %s, event %s", event.Type, event.TaskID, event.Attempt, event.RunID, event.ID)
		}
	}
}

func testFailedWorksetRetryStaysTerminal(t *testing.T, ctx context.Context, initial *Coordinator, history []RunEvent, paused *TodoItem, pauseError, resumeError error) {
	t.Helper()
	if paused.FailureEvent == nil || !strings.Contains(paused.Detail, pauseError.Error()) ||
		paused.ExecutionReceipt.WorksetRetryPause.AttemptsUsed != 1 || paused.ExecutionReceipt.WorksetRetryPause.Fingerprint == "" {
		t.Fatalf("pause lost canonical failed-attempt evidence: detail=%q receipt=%+v", paused.Detail, paused.ExecutionReceipt.WorksetRetryPause)
	}
	sealed := ReduceToSessionData(history)
	resumed, _ := resumeWorksetTestCoordinator(t, initial, sealed, 3, "resumed-failed-workset")
	resumed.sessionTime = time.Now().Add(-2 * time.Second)
	var attempts atomic.Int32
	resumed.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if id, _ := ctx.Value(todoIDKey{}).(string); id == paused.ID {
			resumed.SetBudget(1, 0)
			attempts.Add(1)
			return nil, resumeError
		}
		return textAgentResult("reviewed"), nil
	}})
	_, _ = resumed.ResumeInterruptedTasks(WithSessionResume(ctx))
	current := todoByID(t, resumed, paused.ID)
	if attempts.Load() != 1 || current.Status != TaskError && current.Status != TaskBlocked ||
		current.FailureEvent == nil || !strings.Contains(current.Detail, resumeError.Error()) {
		t.Fatalf("resumed failure did not become terminal: calls=%d status=%s detail=%s", attempts.Load(), current.Status, current.Detail)
	}
	oldReceipt := latestExecutionReceiptWithTranscript(current, paused.ExecutionReceipt.RunID)
	if oldReceipt == nil || !sameCanonicalEvidence(oldReceipt, paused.ExecutionReceipt) ||
		current.ExecutionReceipt == nil || current.ExecutionReceipt.Succeeded() || current.ExecutionReceipt.RunID != resumed.executionRunID {
		t.Fatal("resume lost either failed-attempt receipt")
	}
	for _, item := range sealed.Tasks {
		if item.Status == TaskDone && !sameCanonicalEvidence(item.ExecutionReceipt, todoByID(t, resumed, item.ID).ExecutionReceipt) {
			t.Fatalf("resume reopened an accepted sibling %s", item.ID)
		}
	}
}

func testMixedWorksetSecondCutoff(t *testing.T, ctx context.Context, initial *Coordinator, history []RunEvent, paused *TodoItem, pending []*TodoItem) {
	t.Helper()
	const concurrency = 3
	resumed, _ := resumeWorksetTestCoordinator(t, initial, ReduceToSessionData(history), concurrency, "resumed-mixed-workset")
	resumed.sessionTime = time.Now().Add(-2 * time.Second)
	resumed.terminalLifecycleRunID = resumed.executionRunID
	wave := concurrentWorksetTestWorker(concurrency, func() { resumed.SetBudget(1, 0) }, nil)
	worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		taskID, _ := ctx.Value(todoIDKey{}).(string)
		if taskID == paused.ID {
			model, _ := ctx.Value(modelKey{}).(string)
			if !resumed.ownsWorksetQuotaDrain(ctx, model) {
				return nil, errors.New("cold resumed worker lost quota drain admission")
			}
			return textAgentResult("reviewed after checkpoint"), nil
		}
		return wave.Stream(ctx, call)
	}})
	resumed.workerAgentOverride = worker
	_, stopped, err := resumed.resumeInvocationTasks(WithSessionResume(ctx), "same workset", false)
	result := resumed.LastRunResult()
	if !stopped || result == nil || result.Outcome != RunOutcomePartial || result.StopReason != StopReasonBudgetExceeded || wave.Calls() != concurrency || worker.Calls() != concurrency+1 {
		t.Fatalf("second cutoff: stopped=%t result=%+v wave=%d total=%d err=%v", stopped, result, wave.Calls(), worker.Calls(), err)
	}
	if current := todoByID(t, resumed, paused.ID); current.Status != TaskDone || latestExecutionReceiptWithTranscript(current, paused.ExecutionReceipt.RunID) == nil {
		t.Fatal("resume lost the original quota-paused attempt receipt")
	}
	stillPending := 0
	for _, item := range pending {
		if todoByID(t, resumed, item.ID).Status == TaskPending {
			stillPending++
		}
	}
	if stillPending != len(pending)-concurrency {
		t.Fatalf("second cutoff left %d pending leaves out of %d", stillPending, len(pending))
	}
}

func concurrentWorksetTestWorker(concurrency int, ready func(), settle func(context.Context) error) *scriptedWorker {
	var started atomic.Int32
	allStarted := make(chan struct{})
	return scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if int(started.Add(1)) == concurrency {
			ready()
			close(allStarted)
		}
		select {
		case <-allStarted:
			if settle != nil {
				if err := settle(ctx); err != nil {
					return nil, err
				}
			}
			return textAgentResult("reviewed the assigned item"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}})
}

func resumeWorksetTestCoordinator(t *testing.T, original *Coordinator, sealed *SessionData, concurrency int, runID string) (*Coordinator, *scriptedWorker) {
	t.Helper()
	resumed := newTestCoordinator(t, withCoordinatorWorkspace(original.session.Workspace))
	resumed.executionRunID = runID
	resumed.session = original.session
	resumed.projectDir = original.projectDir
	resumed.maxConcurrent = concurrency
	resumed.SetExecutionRegistry(original.executionRegistry)
	store, err := NewEventStore(resumed.session.Workspace, resumed.executionRunID, "session-graceful-workflow")
	if err != nil {
		t.Fatal(err)
	}
	resumed.eventStore = store
	store.SetBranchID(original.activeBranchID())
	resumed.hydrateEmittedEventKeys(original.activeBranchID())
	resumed.phaseWorkflow, err = newRuntimeWorkflow(resumed.session)
	if err != nil {
		t.Fatal(err)
	}
	resumed.SetSessionData(sealed)
	if err := resumed.resolveRunInputsForInvocation(WithSessionResume(t.Context()), "resume the same workset"); err != nil {
		t.Fatal(err)
	}
	worker := concurrentWorksetTestWorker(concurrency, func() {}, nil)
	resumed.workerAgentOverride = worker
	return resumed, worker
}

func TestWorksetQueueResumeHonorsResolvedRecoveryPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		profile  ExecutionProfileName
		policy   RecoveryPolicy
		eligible bool
		requeued bool
	}{
		{name: "explicit retry", profile: ProfileStrictVerification, policy: RecoveryRetry, eligible: true},
		{name: "released first dispatch", profile: ProfileStrictVerification, policy: RecoveryRetry, eligible: true, requeued: true},
		{name: "released with manual recovery", profile: ProfileStrictVerification, policy: RecoveryManual, requeued: true},
		{name: "reconcile default", profile: ProfileStrictVerification},
		{name: "explicit reconcile", profile: ProfileDefault, policy: RecoveryReconcile},
		{name: "manual", profile: ProfileDefault, policy: RecoveryManual},
		{name: "never", profile: ProfileDefault, policy: RecoveryNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCoordinator(t)
			c.SetExecutionProfile(builtinProfile(t, tc.profile))
			item := &TodoItem{Status: TaskPending, SideEffect: SideEffectNone, Recovery: tc.policy,
				WorksetBinding: &WorksetBinding{}, ResourceScopeSnapshot: &TaskResourceScopeSnapshot{}}
			if tc.requeued {
				item.OccurrenceRevision = 2
				item.Detail, item.RecoveryState = collectionDispatchResumeDetail, RecoveryStateNotStarted
			}
			if got := c.pendingWorksetLeaf(item); got != tc.eligible {
				t.Fatalf("parallel resume eligibility = %t, want %t", got, tc.eligible)
			}
		})
	}
}

func TestStructuredFanOutPublishesWorksetWithOneCheckpoint(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{true, false} {
		name := "complete batch"
		if fail {
			name = "failed append leaves no prefix"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newTestCoordinator(t)
			manager, err := agent.NewProviderManager("http://127.0.0.1:1/v1", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			c.providerManager = manager
			c.eventStore, err = NewEventStore(c.session.Workspace, c.executionRunID, "workset-batch")
			if err != nil {
				t.Fatal(err)
			}
			journal := &worksetCreationJournal{AtomicEventJournal: c.EventJournal().(AtomicEventJournal)}
			refused := errors.New("fixture interrupted workset creation")
			if fail {
				journal.failure = refused
			}
			c.SetEventJournal(journal)
			const count = 80
			manifest := WorksetManifest{SchemaVersion: WorksetSchemaVersion}
			for n := range count {
				manifest.Items = append(manifest.Items, WorksetItem{Key: fmt.Sprint(n + 1)})
			}
			body, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			writeWorksetManifest(t, c.session.Workspace, string(body))
			checkpoints := 0
			c.taskTracker.TodoList().onChange = func() { checkpoints++ }
			// Stop at the pre-scheduler status projection to inspect the same
			// creation boundary after either a failed or a committed append.
			const created = "workset published before scheduler"
			c.reportStatus = func(event StatusEvent) {
				if event.Type == "todos_updated" && len(c.taskTracker.TodoList().Items()) == count {
					panic(created)
				}
			}
			var stopped any
			func() {
				defer func() { stopped = recover() }()
				_, err = c.ExecuteTasks(t.Context(), []TaskDef{{
					Agent: "worker", Goal: "inspect each assigned item", SideEffect: SideEffectNone,
					FanOut: &FanOutSpec{Source: "manifest.json", GoalTemplate: "inspect the assigned item"},
				}})
			}()
			if journal.batches != 1 || journal.members != count {
				t.Fatalf("creation batches=%d members=%d, want one batch of %d (dispatch: %v)", journal.batches, journal.members, count, err)
			}
			if fail {
				if !errors.Is(err, refused) || stopped != nil || checkpoints != 0 || len(c.taskTracker.TodoList().Items()) != 0 {
					t.Fatalf("failed commit exposed a workset prefix: %v, stop=%v, checkpoints=%d", err, stopped, checkpoints)
				}
				return
			}
			if stopped != created || checkpoints != 1 {
				t.Fatalf("successful commit must publish all members together: stop=%v checkpoints=%d", stopped, checkpoints)
			}
			states := c.WorksetGroupStates()
			if len(states) != 1 || states[0].Expected != count || states[0].Pending != count || states[0].Failed != 0 {
				t.Fatalf("workset projection lost receipt membership: %+v", states)
			}
		})
	}
}

type worksetCreationJournal struct {
	AtomicEventJournal
	batches int
	members int
	failure error
}

func (j *worksetCreationJournal) AppendBatchAtHead(ctx context.Context, events []RunEvent, head string) ([]RunEvent, error) {
	if len(events) != 0 && events[0].Type == string(EventTaskCreated) {
		j.batches++
		j.members += len(events)
		if j.failure != nil {
			return nil, j.failure
		}
	}
	return j.AtomicEventJournal.AppendBatchAtHead(ctx, events, head)
}

func TestStructuredFanOutUsesValidatedManifestBindings(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	c.executionRunID = "run-1"
	manifestPath := writeWorksetManifest(t, c.session.Workspace, `{"schema_version":1,"items":[{"key":"alpha","bindings":{"name":"alpha","input":"a.txt"},"touched_paths":["internal/team/z.go","internal/team/a.go","internal/team/z.go"]},{"key":"beta","bindings":{"name":"beta","input":"b.txt"},"touched_paths":["cmd/hufu/main.go"]}]}`)
	parent := TaskDef{ID: "prepare", Agent: "worker", InvariantVerification: InvariantVerificationReport, FanOut: &FanOutSpec{Source: "manifest.json", GoalTemplate: "process {name} from {input}"}}
	tasks, err := c.expandFanOutTasks(t.Context(), []TaskDef{parent})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 || tasks[0].Goal != "process alpha from a.txt" || tasks[1].WorksetBinding == nil {
		t.Fatalf("structured fan-out = %#v", tasks)
	}
	if tasks[0].WorksetBinding.ItemKey != "alpha" || tasks[1].WorksetBinding.ItemKey != "beta" || tasks[0].WorksetBinding.SourceArtifactID == "" {
		t.Fatalf("missing immutable workset binding: %#v", tasks)
	}
	if got := tasks[0].WorksetBinding.TouchedPaths; len(got) != 2 || got[0] != "internal/team/a.go" || got[1] != "internal/team/z.go" {
		t.Fatalf("touched paths were not normalized and frozen: %#v", got)
	}
	if tasks[0].InvariantVerification != InvariantVerificationReport || tasks[1].InvariantVerification != InvariantVerificationReport {
		t.Fatalf("fan-out children lost invariant verification mode: %#v", tasks)
	}
	if tasks[0].WorksetBinding.WorksetID != tasks[1].WorksetBinding.WorksetID {
		t.Fatal("children do not share one workset identity")
	}
	// The committed workset is frozen at expansion time; rewriting the
	// source afterwards must not change the receipt.
	originalSource := tasks[0].WorksetBinding.SourceSHA256
	if err := os.WriteFile(manifestPath, []byte(`{"schema_version":1,"items":[{"key":"changed","bindings":{"name":"changed","input":"c.txt"}}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	receipts, err := buildWorksetReceipts(tasks, []string{"child-1", "child-2"}, "run-1")
	if err != nil || receipts[tasks[0].WorksetBinding.WorksetID].SourceSHA256 != originalSource {
		t.Fatalf("committed workset changed after source mutation: receipts=%#v err=%v", receipts, err)
	}
}

func TestTaskGoalContractCarriesArtifactFanOutBeforeExpansion(t *testing.T) {
	t.Parallel()
	session := &TeamSession{
		Config: agent.TeamConfig{Delegation: agent.DelegationPolicy{BindTaskGoalContracts: true}},
		ContractTasks: []TaskDef{{
			ID: "review-workset", Agent: "reviewer",
			FanOut: &FanOutSpec{SourceArtifact: FactRef{TaskID: "producer", Artifact: "manifest"}, GoalTemplate: "review {key}"},
		}},
	}
	bound, _, err := CompileTaskGoalContracts(session, []TaskDef{{Agent: "reviewer", Goal: "review workset", ContractID: "review-workset"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(bound) != 1 || bound[0].FanOut == nil || bound[0].FanOut.SourceArtifact.Artifact != "manifest" {
		t.Fatalf("static contract did not carry fan-out: %#v", bound)
	}
}

func TestTaskGoalInvariantContractPropagatesThroughFanOutAndSubmission(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	writeWorksetManifest(t, workspace, `{"schema_version":1,"items":[{"key":"one","bindings":{"key":"one"}}]}`)
	session := &TeamSession{
		Workspace: workspace,
		Config:    agent.TeamConfig{Delegation: agent.DelegationPolicy{BindTaskGoalContracts: true}},
		ContractTasks: []TaskDef{{
			ID: "review-workset", Agent: "reviewer",
			InvariantVerification: InvariantVerificationReport,
			Execution:             ExecutionContract{RequiresResult: true, ToolSequence: []string{"submit_result"}},
			FanOut:                &FanOutSpec{Source: "manifest.json", GoalTemplate: "review {key}"},
		}},
	}
	bound, effective, err := CompileTaskGoalContracts(session, []TaskDef{{Agent: "reviewer", Goal: "review workset", ContractID: "review-workset"}})
	if err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{session: session, executionRunID: "run-1"}
	expanded, err := c.expandFanOutTasks(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	if len(expanded) != 1 || len(effective) != 1 || effective[0].InvariantVerification != InvariantVerificationReport {
		t.Fatalf("compiled fan-out invariant projection = expanded=%#v effective=%#v", expanded, effective)
	}
	item := todoItemFromSpec(TodoSpec{
		PlanTaskID: expanded[0].ID, Agent: expanded[0].Agent, Desc: expanded[0].Goal,
		InvariantVerification: expanded[0].InvariantVerification,
		ContractID:            expanded[0].ContractID, ContractHash: expanded[0].ContractHash, ContractRevision: expanded[0].ContractRevision,
		Execution: expanded[0].Execution, WorksetBinding: expanded[0].WorksetBinding,
	}, "task-1")
	submission := taskResultSubmissionContractForTask(taskDefFromTodoItem(item))
	if item.InvariantVerification != InvariantVerificationReport || submission.InvariantVerification != InvariantVerificationReport {
		t.Fatalf("durable submission contract lost invariant policy: item=%#v submission=%#v", item, submission)
	}
	if _, err := decodeSubmitResultInput([]byte(`{"status":"success","summary":"checked","invariant_assessments":[{"invariant_id":"safe","status":"preserved","summary":"preserved"}]}`), submission); err != nil {
		t.Fatalf("report-mode submission was rejected: %v", err)
	}
}

func TestStructuredFanOutRejectsInvalidManifestAtomically(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"zero-byte source": "",
		"duplicate key":    `{"schema_version":1,"items":[{"key":"same","bindings":{"x":"1"}},{"key":"same","bindings":{"x":"2"}}]}`,
		"empty key":        `{"schema_version":1,"items":[{"key":"","bindings":{"x":"1"}}]}`,
		"bad schema":       `{"schema_version":99,"items":[{"key":"one","bindings":{"x":"1"}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCoordinator(t)
			writeWorksetManifest(t, c.session.Workspace, content)
			if expanded, err := c.expandFanOutTasks(t.Context(), []TaskDef{
				{Agent: "other", Goal: "must not commit"},
				{Agent: "worker", FanOut: &FanOutSpec{Source: "manifest.json", GoalTemplate: "{x}"}},
			}); err == nil || expanded != nil {
				t.Fatalf("invalid manifest was partially expanded: expanded=%#v err=%v", expanded, err)
			}
		})
	}
}

func TestStructuredFanOutAcceptsProducerManifestV2(t *testing.T) {
	t.Parallel()
	manifest, err := decodeWorksetManifest([]byte(`{"schema_version":2,"scope":{"satisfied":true},"items":[{"key":"one","bindings":{"x":"1"}}]}`))
	if err != nil {
		t.Fatalf("decode v2 workset manifest: %v", err)
	}
	if manifest.SchemaVersion != 2 || len(manifest.Items) != 1 || manifest.Items[0].Key != "one" {
		t.Fatalf("decoded manifest = %#v", manifest)
	}
}

func TestStructuredFanOutResolvesOpaqueSourceArtifactAndInputIntegrity(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	c.executionRunID = "run-1"
	workspace := c.session.Workspace
	store, err := NewFileArtifactStore(workspace, workspace)
	if err != nil {
		t.Fatal(err)
	}
	producer := c.taskTracker.TodoList().AddBatch([]TodoSpec{{PlanTaskID: "producer", Agent: "producer", Desc: "produce manifest"}})[0]
	producer.Status = TaskDone

	// Every item carries its own opaque input so each child must keep the
	// binding of its own position, not the first or last one.
	keys := []string{"alpha", "beta", "gamma"}
	inputs := make([]ArtifactRef, 0, len(keys))
	manifest := WorksetManifest{SchemaVersion: 1}
	for _, key := range keys {
		input, err := store.Put(context.Background(), PutArtifactRequest{Content: []byte("input " + key), Path: "inputs/" + key + ".txt", Kind: "input", RunID: "run-1", TaskID: producer.ID, Attempt: 1, Agent: "producer"})
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, input.ArtifactRef)
		manifest.Items = append(manifest.Items, WorksetItem{Key: key, Bindings: map[string]string{"name": key}, Inputs: []ArtifactRef{input.ArtifactRef}})
	}
	manifestBytes, _ := json.Marshal(manifest)
	manifestRef, err := store.Put(context.Background(), PutArtifactRequest{Content: manifestBytes, Path: "manifests/workset.json", Kind: "workset_manifest", RunID: "run-1", TaskID: producer.ID, Attempt: 1, Agent: "producer"})
	if err != nil {
		t.Fatal(err)
	}
	c.taskResults = map[string]*TaskResult{producer.ID: {
		TaskID: producer.ID, Attempt: 1, Agent: "producer", Status: TaskResultStatusSuccess,
		Artifacts: append([]ArtifactRef{manifestRef.ArtifactRef}, inputs...),
	}}
	tasks, err := c.expandFanOutTasks(t.Context(), []TaskDef{{ID: "producer", Agent: "worker", FanOut: &FanOutSpec{
		SourceArtifact: FactRef{TaskID: "producer", Artifact: manifestRef.ID}, GoalTemplate: "process {name}",
	}}})
	if err != nil || len(tasks) != len(keys) {
		t.Fatalf("opaque source artifact expansion = %#v err=%v", tasks, err)
	}
	for i, task := range tasks {
		if task.Goal != "process "+keys[i] || task.WorksetBinding == nil || task.WorksetBinding.ItemKey != keys[i] {
			t.Fatalf("child %d = %#v, want key %q", i, task, keys[i])
		}
		if len(task.WorksetBinding.Inputs) != 1 || task.WorksetBinding.Inputs[0].ID != inputs[i].ID {
			t.Fatalf("child %d lost its opaque input binding: %#v", i, task.WorksetBinding)
		}
	}

	// The receipts built from this expansion feed the group gate: one partial
	// child among otherwise verified children fails workset_complete.
	specs := make([]TodoSpec, 0, len(tasks))
	for _, task := range tasks {
		specs = append(specs, TodoSpec{PlanTaskID: task.ID, Agent: task.Agent, Desc: task.Goal, WorksetBinding: cloneWorksetBinding(task.WorksetBinding)})
	}
	children := c.taskTracker.TodoList().AddBatch(specs)
	ids := make([]string, len(children))
	for i, child := range children {
		ids[i] = child.ID
		child.Status = TaskDone
		child.VerifyResult = &VerificationResult{ExitCode: 0}
		status := TaskResultStatusSuccess
		if i == 1 {
			status = TaskResultStatusPartial
		}
		child.TypedResult = &TaskResult{TaskID: child.ID, Status: status, Summary: "processed", Source: "submitted"}
	}
	receipts, err := buildWorksetReceipts(tasks, ids, c.executionRunID)
	if err != nil {
		t.Fatal(err)
	}
	children[0].WorksetReceipt = receipts[tasks[0].WorksetBinding.WorksetID]
	result, err := c.executeWorksetCompleteVerification(context.Background(), VerificationSpec{
		Type: VerifyWorksetComplete, WorksetSourceTask: "producer", WorksetRequireTerminal: true, WorksetRequireVerified: true,
	})
	if err == nil || result == nil || result.ExitCode == 0 {
		t.Fatalf("workset_complete accepted a partial child: result=%#v err=%v", result, err)
	}
}

func TestWorksetReceiptBindsEveryChildAndReplays(t *testing.T) {
	t.Parallel()
	source := ArtifactRef{ID: "artifact-1", SHA256: strings.Repeat("a", 64), RunID: "run-1", TaskID: "prepare", Attempt: 1, Agent: "producer"}
	tasks := []TaskDef{
		{WorksetBinding: &WorksetBinding{WorksetID: "workset-1", ParentTaskID: "prepare", ItemKey: "a", SourceArtifactID: source.ID, SourceSHA256: source.SHA256, SourceArtifact: source}},
		{WorksetBinding: &WorksetBinding{WorksetID: "workset-1", ParentTaskID: "prepare", ItemKey: "b", SourceArtifactID: source.ID, SourceSHA256: source.SHA256, SourceArtifact: source}},
	}
	receipts, err := buildWorksetReceipts(tasks, []string{"11", "12"}, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	receipt := receipts["workset-1"]
	if receipt == nil || receipt.ItemCount != 2 || receipt.Children["a"] != "11" || receipt.Children["b"] != "12" {
		t.Fatalf("receipt = %#v", receipt)
	}
	tasks[0].WorksetBinding.TouchedPaths = []string{"internal/team/a.go"}
	raw, _ := json.Marshal(map[string]any{"id": "11", "status": "pending", "workset_binding": tasks[0].WorksetBinding, "workset_receipt": receipt})
	projected := ReduceToTodoList([]RunEvent{{Type: "task_created", TaskID: "11", Payload: raw}})
	if len(projected) != 1 || projected[0].WorksetBinding == nil || projected[0].WorksetReceipt == nil || projected[0].WorksetReceipt.Children["b"] != "12" || len(projected[0].WorksetBinding.TouchedPaths) != 1 || projected[0].WorksetBinding.TouchedPaths[0] != "internal/team/a.go" {
		t.Fatalf("replayed workset projection = %#v", projected)
	}
}

func TestStructuredWorksetRejectsInvalidTouchedPath(t *testing.T) {
	t.Parallel()
	for _, touchedPath := range []string{"*", "../escape.go", `/absolute.go`, `internal\\team\\file.go`} {
		manifestBytes, err := json.Marshal(WorksetManifest{SchemaVersion: WorksetSchemaVersion, Items: []WorksetItem{{Key: "one", TouchedPaths: []string{touchedPath}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeWorksetManifest(manifestBytes); err == nil {
			t.Fatalf("invalid touched path %q was accepted", touchedPath)
		}
	}
}

// Legacy workspace-relative TSV fan-out still expands (parity with the
// artifact-backed path is covered by workset_legacy_compare_test.go) but the
// policy lint must flag it as deprecated without blocking the team.
func TestLegacyTSVFanOutEmitsWarningOnlyDeprecation(t *testing.T) {
	t.Parallel()
	session := &TeamSession{ContractTasks: []TaskDef{{
		ID:     "legacy",
		FanOut: &FanOutSpec{Source: "inputs/items.tsv", GoalTemplate: "process {item}"},
	}}}
	var deprecated bool
	for _, finding := range ValidateTeamPolicyContracts(session) {
		if finding.Code == FindingLegacyFanOutDeprecated {
			deprecated = finding.Severity == FindingSeverityWarning
		}
	}
	if !deprecated {
		t.Fatal("legacy TSV fan-out did not emit a warning-only deprecation finding")
	}
}

// A model step refused by the run's token ledger after its worker started must
// stop the run at that admission boundary: no retry is consumed, no terminal
// failure is persisted, and the occurrence stays resumable.
func TestWorksetStepRefusalKeepsOccurrenceResumable(t *testing.T) {
	c, store := newDrainedWorkflow(t, 1, true)
	c.wrapUp.Store(0)
	c.reportStatus = func(StatusEvent) {}
	c.session.Agents["worker"].MaxRetries = 0
	c.session.Agents["worker"].Generation.MaxTokens = "2000"
	c.session.Config.Reliability.MaxTokensPerAttempt = 1000
	c.session.Config.Reliability.MaxTokensPerAttemptSet = true
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	manifest := WorksetManifest{SchemaVersion: WorksetSchemaVersion, Items: []WorksetItem{{Key: "1", Bindings: map[string]string{"key": "1"}}}}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeWorksetManifest(t, c.session.Workspace, string(data))
	leaf := TaskDef{
		Agent: "worker", ID: "verify", ContractID: "verify", Goal: "verify inputs",
		Phase: PhaseVerify, Optional: true, SideEffect: SideEffectNone, Recovery: RecoveryRetry,
		FanOut: &FanOutSpec{Source: "manifest.json", GoalTemplate: "verify inputs {key}"},
	}
	// The per-attempt cap admits the dispatch hold, while the worker's prepared
	// step carries the full output allowance, so the refusal arrives from the
	// step admission instead of the scheduler.
	const budget, reserve = 1600, 100
	c.SetBudget(0, budget)
	c.SetWrapUpTokenReserve(reserve)
	var reachedProvider atomic.Bool
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		// The override owns the fantasy step loop, so it makes the step
		// admission call that a real model agent would make. The prepared
		// step reserves the output allowance on top of the dispatch hold the
		// scheduler admitted, which exceeds the work ceiling.
		_, _, err := call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{Messages: call.Messages})
		if err != nil {
			return nil, err
		}
		reachedProvider.Store(true)
		return textAgentResult("unexpected provider call"), nil
	}})
	message, err := c.ExecuteTasks(ctx, []TaskDef{leaf})
	if err != nil || !strings.Contains(message, "pending for resume") {
		t.Fatalf("step refusal = %q, %v; want a resumable cutoff", message, err)
	}
	if reachedProvider.Load() || !c.workflowDispatchDraining() {
		t.Fatalf("step refusal reached provider=%t draining=%t", reachedProvider.Load(), c.workflowDispatchDraining())
	}
	if _, ok := c.finalizeWorkflowWrapUp(ctx); !ok || c.LastRunResult().StopReason != StopReasonBudgetExceeded {
		t.Fatal("step refusal did not seal a resumable workflow")
	}
	c.FinalizeRun(ctx, c.LastRunResult(), nil)
	sealed := ReduceToSessionData(mustReadEvents(t, store))
	if sealed.RunResult.Outcome != RunOutcomePartial || len(sealed.Tasks) != 2 {
		t.Fatalf("sealed refusal outcome=%+v tasks=%d", sealed.RunResult, len(sealed.Tasks))
	}
	refused := sealed.Tasks[1]
	if !strings.Contains(refused.Detail, "token budget admission refused") {
		t.Fatalf("refusal detail = %q, want the model step admission", refused.Detail)
	}
	if refused.Status != TaskPending || refused.Retries != 0 || refused.FailureEvent != nil ||
		refused.ExecutionReceipt == nil || refused.ExecutionReceipt.Succeeded() {
		t.Fatalf("refused occurrence = %s retries=%d failure=%+v receipt=%+v", refused.Status, refused.Retries, refused.FailureEvent, refused.ExecutionReceipt)
	}

	resumed, _ := resumeWorksetTestCoordinator(t, c, sealed, 1, "resumed-step-refusal")
	count, err := resumed.ResumeInterruptedTasks(WithSessionResume(ctx))
	if err != nil || count != 1 {
		t.Fatalf("resume after step refusal = %d, %v", count, err)
	}
	if current := todoByID(t, resumed, refused.ID); current.Status != TaskDone || current.Retries != 0 {
		t.Fatalf("resumed occurrence = %s retries=%d, want done without a consumed retry", current.Status, current.Retries)
	}
}

// A step refusal also stops a run whose scheduler was not built in drain mode:
// the occurrence returns to pending without a retry or terminal failure, and
// the run reports a resumable token cutoff instead of a failed task.
func TestPlainTaskStepRefusalKeepsOccurrenceResumable(t *testing.T) {
	c, store := newDrainedWorkflow(t, 1, false)
	c.wrapUp.Store(0)
	c.reportStatus = func(StatusEvent) {}
	c.session.Agents["worker"].MaxRetries = 0
	c.session.Agents["worker"].Generation.MaxTokens = "2000"
	c.session.Config.Reliability.MaxTokensPerAttempt = 1000
	c.session.Config.Reliability.MaxTokensPerAttemptSet = true
	const budget, reserve = 1600, 100
	c.SetBudget(0, budget)
	c.SetWrapUpTokenReserve(reserve)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var reachedProvider atomic.Bool
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		_, _, err := call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{Messages: call.Messages})
		if err != nil {
			return nil, err
		}
		reachedProvider.Store(true)
		return textAgentResult("unexpected provider call"), nil
	}})
	task := TaskDef{
		Agent: "worker", ID: "verify", ContractID: "verify", Goal: "verify inputs",
		Phase: PhaseVerify, Optional: true, SideEffect: SideEffectNone, Recovery: RecoveryRetry,
	}
	message, err := c.ExecuteTasks(ctx, []TaskDef{task})
	if err != nil || !strings.Contains(message, "pending for resume") {
		t.Fatalf("step refusal = %q, %v; want a resumable cutoff", message, err)
	}
	if reachedProvider.Load() || !c.workflowDispatchDraining() {
		t.Fatalf("step refusal reached provider=%t draining=%t", reachedProvider.Load(), c.workflowDispatchDraining())
	}

	if _, ok := c.finalizeWorkflowWrapUp(ctx); !ok || c.LastRunResult().StopReason != StopReasonBudgetExceeded {
		t.Fatal("step refusal did not seal a resumable workflow")
	}
	c.FinalizeRun(ctx, c.LastRunResult(), nil)
	sealed := ReduceToSessionData(mustReadEvents(t, store))
	if sealed.RunResult.Outcome != RunOutcomePartial || len(sealed.Tasks) != 2 {
		t.Fatalf("sealed refusal outcome=%+v tasks=%d", sealed.RunResult, len(sealed.Tasks))
	}
	refused := sealed.Tasks[1]
	if refused.Status != TaskPending || refused.Retries != 0 || refused.FailureEvent != nil ||
		refused.ExecutionReceipt == nil || refused.ExecutionReceipt.Succeeded() {
		t.Fatalf("refused occurrence = %s retries=%d failure=%+v receipt=%+v", refused.Status, refused.Retries, refused.FailureEvent, refused.ExecutionReceipt)
	}
}
