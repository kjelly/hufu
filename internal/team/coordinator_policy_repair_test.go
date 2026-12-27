package team

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
)

func TestCoordinatorPolicyRepairIsDeterministicAndBounded(t *testing.T) {
	t.Parallel()
	c := &Coordinator{taskTracker: NewTaskTracker()}
	violation := &delegationPolicyViolation{message: "worker already has a terminal result"}

	first, exhausted := c.coordinatorPolicyRepairPrompt(violation)
	if exhausted || !strings.Contains(first, "Attempt 1/2") || !strings.Contains(first, "call finish directly") {
		t.Fatalf("first repair prompt=%q exhausted=%v", first, exhausted)
	}
	second, exhausted := c.coordinatorPolicyRepairPrompt(violation)
	if exhausted || !strings.Contains(second, "Attempt 2/2") {
		t.Fatalf("second repair prompt=%q exhausted=%v", second, exhausted)
	}
	third, exhausted := c.coordinatorPolicyRepairPrompt(violation)
	if !exhausted || !strings.HasPrefix(third, coordinatorPolicyRepairExhaustedPrefix) {
		t.Fatalf("third repair prompt=%q exhausted=%v", third, exhausted)
	}
	if !c.IsWrapUp() {
		t.Fatal("repair exhaustion must enter wrap-up")
	}
	fourth, exhausted := c.coordinatorPolicyRepairPrompt(violation)
	if !exhausted || !strings.Contains(fourth, "3/2") {
		t.Fatalf("repeated repair prompt=%q exhausted=%v, want latched 3/2 exhaustion", fourth, exhausted)
	}
	if got := c.coordinatorPolicyRepairsAttempt.Load(); got != maxCoordinatorPolicyRepairs+1 {
		t.Fatalf("repair attempts after exhaustion=%d, want %d", got, maxCoordinatorPolicyRepairs+1)
	}
}

func TestCoordinatorPolicyRepairRecognizesProviderWrappedError(t *testing.T) {
	t.Parallel()
	if !isCoordinatorPolicyRepairResult("Error: " + coordinatorPolicyRepairPrefix + "\nAttempt 1/2") {
		t.Fatal("provider-wrapped repair marker was not recognized")
	}
}

func TestCoordinatorPolicyRepairTerminalizesFailedWorkflowImmediately(t *testing.T) {
	t.Parallel()
	c := &Coordinator{
		taskTracker: NewTaskTracker(),
		phaseWorkflow: &runtimeWorkflow{
			enabled: true,
			state:   PhaseFailed,
		},
	}

	prompt, exhausted := c.coordinatorPolicyRepairPrompt(&delegationPolicyViolation{message: "invalid delegation"})
	if !exhausted || !strings.HasPrefix(prompt, coordinatorPolicyRepairExhaustedPrefix) {
		t.Fatalf("failed-workflow repair prompt=%q exhausted=%v", prompt, exhausted)
	}
	if strings.Contains(prompt, "call finish directly") {
		t.Fatalf("failed-workflow repair offered an impossible finish action: %q", prompt)
	}
	if got := c.coordinatorPolicyRepairsAttempt.Load(); got != 1 {
		t.Fatalf("failed-workflow repair attempts=%d, want 1", got)
	}
	if !c.coordinatorPolicyRepairExhausted.Load() || c.coordinatorPolicyRepairPending.Load() || !c.IsWrapUp() {
		t.Fatal("failed-workflow repair must latch exhaustion, clear pending repair, and enter wrap-up")
	}
}

func TestCoordinatorPolicyRepairResponseSetsPendingState(t *testing.T) {
	t.Parallel()
	c := &Coordinator{taskTracker: NewTaskTracker()}
	response := c.coordinatorPolicyRepairResponse(&delegationPolicyViolation{message: "invalid delegation"})
	if !c.coordinatorPolicyRepairPending.Load() {
		t.Fatal("policy repair response did not set pending state")
	}
	if !isCoordinatorPolicyRepairResult(response.Content) {
		t.Fatalf("repair response = %q, want recognizable marker", response.Content)
	}
}

func TestCoordinatorPolicyRepairNeverRedispatchesCompletedWorker(t *testing.T) {
	t.Parallel()
	tracker := NewTaskTracker()
	item := tracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "completed work"}})[0]
	if err := tracker.TodoList().TryUpdateStatusAndOutput(item.ID, TaskDone, "done", "authoritative result"); err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{taskTracker: tracker, session: &TeamSession{Config: agent.TeamConfig{}}}
	c.coordinatorPolicyRepairsAttempt.Store(1)
	c.coordinatorPolicyRepairPending.Store(true)
	err := c.validateDelegationPolicy([]TaskDef{{Agent: "worker", Goal: "repeat completed work"}})
	if err == nil || !strings.Contains(err.Error(), "completed workers may not be redispatched") {
		t.Fatalf("validateDelegationPolicy error=%v", err)
	}
	if got := len(tracker.TodoList().Items()); got != 1 {
		t.Fatalf("rejected repair dispatch created %d tasks", got)
	}
}

func TestCoordinatorPolicyRepairAllowsRedispatchWhenAgentHasUnfinishedWork(t *testing.T) {
	t.Parallel()
	tracker := NewTaskTracker()
	items := tracker.TodoList().AddBatch([]TodoSpec{
		{Agent: "go-reviewer", Desc: "batch 1 (done)"},
		{Agent: "go-reviewer", Desc: "batch 2 (failed)"},
	})
	if err := tracker.TodoList().TryUpdateStatusAndOutput(items[0].ID, TaskDone, "done", "batch 1 result"); err != nil {
		t.Fatal(err)
	}
	if err := tracker.TodoList().TryUpdateStatusAndOutput(items[1].ID, TaskError, "failed", "worker omitted submit_result"); err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{taskTracker: tracker, session: &TeamSession{Config: agent.TeamConfig{}}}
	c.coordinatorPolicyRepairsAttempt.Store(1)
	c.coordinatorPolicyRepairPending.Store(true)
	err := c.validateDelegationPolicy([]TaskDef{{Agent: "go-reviewer", Goal: "review batch 2 retry"}})
	if err != nil {
		t.Fatalf("validateDelegationPolicy failed unexpectedly for agent with unfinished work: %v", err)
	}
}

func TestCompletedPolicyRepairRestoresNormalDelegation(t *testing.T) {
	t.Parallel()
	for _, protected := range []bool{false, true} {
		name := "reusable_role"
		if protected {
			name = "one_shot_role"
		}
		t.Run(name, func(t *testing.T) {
			tracker := NewTaskTracker()
			item := tracker.TodoList().AddBatch([]TodoSpec{{Agent: "analyst", Desc: "completed first stage"}})[0]
			if err := tracker.TodoList().TryUpdateStatusAndOutput(item.ID, TaskDone, "done", "accepted result"); err != nil {
				t.Fatal(err)
			}
			c := &Coordinator{taskTracker: tracker, session: &TeamSession{Config: agent.TeamConfig{}}}
			if protected {
				c.session.Config.Delegation.NoRedispatchAfterSuccess = []string{"analyst"}
			}
			c.coordinatorPolicyRepairPrompt(&delegationPolicyViolation{message: "wrong role in an earlier stage"})
			// Successful agent delegation clears the pending correction while
			// preserving cumulative attempts for the bounded repair budget.
			c.coordinatorPolicyRepairPending.Store(false)
			c.coordinatorPolicyRepairsSuccess.Add(1)
			err := c.validateDelegationPolicy([]TaskDef{{Agent: "analyst", Goal: "perform required next stage"}})
			if protected {
				if err == nil || !strings.Contains(err.Error(), "successful terminal results may not be redispatched in this team") {
					t.Fatalf("explicit team one-shot policy was bypassed: %v", err)
				}
			} else if err != nil {
				t.Fatalf("historical repair attempt prevented normal next-stage work: %v", err)
			}
			if c.coordinatorPolicyRepairsAttempt.Load() != 1 || c.coordinatorPolicyRepairsSuccess.Load() != 1 || c.coordinatorPolicyRepairPending.Load() {
				t.Fatal("normal delegation changed repair accounting")
			}
			// A later violation still uses the remaining budget; completing a
			// correction does not grant unbounded fresh repair attempts.
			if _, exhausted := c.coordinatorPolicyRepairPrompt(&delegationPolicyViolation{message: "later violation"}); exhausted {
				t.Fatal("remaining repair attempt was lost")
			}
			if _, exhausted := c.coordinatorPolicyRepairPrompt(&delegationPolicyViolation{message: "repeated later violation"}); !exhausted {
				t.Fatal("completed correction reset the bounded repair budget")
			}
		})
	}
}

func TestCoordinatorPolicyRepairFinalSummaryUsesTodoEvidence(t *testing.T) {
	t.Parallel()
	tracker := NewTaskTracker()
	item := tracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "completed work"}})[0]
	tracker.TodoList().UpdateStatusAndOutput(item.ID, TaskDone, "done", "authoritative result")
	c := &Coordinator{taskTracker: tracker}
	for i := 0; i < maxCoordinatorPolicyRepairs+1; i++ {
		c.coordinatorPolicyRepairPrompt(&delegationPolicyViolation{message: "invalid delegation"})
	}
	summary := c.finalizeCoordinatorPolicyRepairRun()
	if !strings.Contains(summary, "authoritative result") || strings.Contains(summary, "LLM") {
		t.Fatalf("summary=%q, want deterministic Todo evidence without LLM wording", summary)
	}
}

func TestCoordinatorPolicyRepairProgress(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	reject := func(want int, stop bool) {
		t.Helper()
		prompt, exhausted := c.coordinatorPolicyRepairPrompt(&delegationPolicyViolation{message: "invalid dispatch"})
		if exhausted != stop || !stop && !strings.Contains(prompt, fmt.Sprintf("Attempt %d/2", want)) {
			t.Fatalf("want streak %d, exhausted=%v, got %q", want, stop, prompt)
		}
	}
	complete := func() {
		t.Helper()
		id := addTodo(t, c, "verified work")
		if err := c.taskTracker.TodoList().TryUpdateStatusAndOutput(id, TaskDone, "done", "output"); err != nil {
			t.Fatal(err)
		}
	}

	// Two corrected prerequisite dispatches, then a wrong phase and a
	// wrong evidence selector before the required batch finally succeeds.
	reject(1, false)
	complete()
	reject(1, false)
	complete()
	reject(1, false)
	reject(2, false)
	for range 4 {
		complete()
		reject(1, false)
	}
	complete()
	reject(1, true)
	reject(1, true)
	if got := c.coordinatorPolicyRepairsAttempt.Load(); got != 9 {
		t.Fatalf("latched attempt count = %d", got)
	}
}

func TestCoordinatorPolicyRepairPhaseProgress(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	w := &runtimeWorkflow{enabled: true, state: PhaseExecute, results: map[Phase]PhaseResult{}}
	c.phaseWorkflow = w
	violation := &delegationPolicyViolation{message: "invalid batch"}
	for range 2 {
		c.coordinatorPolicyRepairPrompt(violation)
	}
	w.results[PhaseExecute] = PhaseResult{Status: PhaseStatusSuccess}
	w.state = PhaseVerify
	addTodo(t, c, "pending")
	for i := 1; i <= 3; i++ {
		_, stop := c.coordinatorPolicyRepairPrompt(violation)
		if stop != (i == 3) {
			t.Fatalf("rejection %d: exhausted=%v", i, stop)
		}
	}
}

func TestCoordinatorDispatchGuide(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	w := &runtimeWorkflow{enabled: true, state: PhaseExecute}
	c.phaseWorkflow = w
	c.session.ContractTasks = []TaskDef{
		{ID: "collect", Agent: "worker", Phase: PhaseExecute, Optional: true},
		{ID: "check", Agent: "worker", Phase: PhaseExecute, Optional: true, FanOut: &FanOutSpec{SourceArtifact: FactRef{TaskID: "collect", Artifact: "parts"}, BindSourceEvidence: true}},
		{ID: "close", Agent: "worker", Phase: PhaseExecute, Optional: true, EvidenceInventory: &EvidenceInventorySpec{Contracts: []string{"collect", "check"}}},
		{ID: "deliver", Agent: "worker", Phase: PhaseExecute, EvidenceInventory: &EvidenceInventorySpec{Contracts: []string{"close"}}},
		{ID: "verify", Agent: "worker", Phase: PhaseVerify},
	}
	for _, task := range c.session.ContractTasks {
		w.addPhaseContractHint(task)
	}
	complete := func(contract string) {
		t.Helper()
		tl := c.taskTracker.TodoList()
		item := tl.AddBatch([]TodoSpec{{Agent: "worker", ContractID: contract, Desc: contract}})[0]
		if err := tl.SetTypedResult(item.ID, &TaskResult{Status: TaskResultStatusSuccess}); err != nil {
			t.Fatal(err)
		}
		if err := tl.TryUpdateStatusAndOutput(item.ID, TaskDone, "done", "result"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"collect", "close", "deliver", "verify"} {
		guide := c.dispatchGuide()
		if strings.Count(guide, "contract_id=") != 1 || !strings.Contains(guide, "contract_id="+strconv.Quote(id)) || strings.Contains(guide, "omit evidence_from") != (id == "close" || id == "deliver") {
			t.Fatalf("next %s: %q", id, guide)
		}
		if id == "deliver" {
			prompt, _ := c.coordinatorPolicyRepairPrompt(&delegationPolicyViolation{message: "wrong phase"})
			if !strings.Contains(prompt, guide) {
				t.Fatalf("missing current guidance: %q", prompt)
			}
			w.state = PhaseVerify
		}
		complete(id)
	}
}

func TestCoordinatorDispatchGuideAfterRequiredVerification(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	w := &runtimeWorkflow{
		enabled: true, state: PhaseVerify, results: map[Phase]PhaseResult{},
		phaseContracts:         map[Phase]map[string]bool{PhaseVerify: {"verify": true}},
		phaseOptionalContracts: map[Phase]map[string]bool{PhaseVerify: {"critic": true}},
	}
	c.phaseWorkflow = w
	c.session.ContractTasks = []TaskDef{
		{ID: "verify", Agent: "worker", Phase: PhaseVerify},
		{ID: "critic", Agent: "worker", Phase: PhaseVerify, Optional: true, EvidenceInventory: &EvidenceInventorySpec{Contracts: []string{"verify"}}},
	}
	for _, task := range c.session.ContractTasks {
		w.addPhaseContractHint(task)
	}
	complete := func(contract string) {
		t.Helper()
		tl := c.taskTracker.TodoList()
		item := tl.AddBatch([]TodoSpec{{Agent: "worker", ContractID: contract, Phase: PhaseVerify, Desc: contract}})[0]
		if err := tl.SetTypedResult(item.ID, &TaskResult{Status: TaskResultStatusSuccess}); err != nil {
			t.Fatal(err)
		}
		if err := tl.TryUpdateStatusAndOutput(item.ID, TaskDone, "done", "result"); err != nil {
			t.Fatal(err)
		}
		if err := w.observe(tl.Items()); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.requireFinished(); err == nil {
		t.Fatal("finish accepted before required verification")
	}
	if guide := c.dispatchGuide(); !strings.Contains(guide, `contract_id="verify"`) || strings.Contains(guide, "Call finish") || strings.Contains(guide, `contract_id="critic"`) {
		t.Fatalf("before verification: %q", guide)
	}
	complete("verify")
	for _, wantCritic := range []bool{true, false} {
		guide := c.dispatchGuide()
		if w.State() != PhaseVerify || !w.verificationSatisfied() {
			t.Fatal("VERIFY should remain open but eligible for finish")
		}
		if strings.Contains(guide, "Required batch") || strings.Contains(guide, `contract_id="verify"`) || !strings.Contains(guide, "Call finish") || strings.Contains(guide, `contract_id="critic"`) != wantCritic {
			t.Errorf("optional critic available=%t: %q", wantCritic, guide)
		}
		if wantCritic {
			complete("critic")
		}
	}
	if err := w.requireFinished(); err != nil || w.State() != PhaseDone {
		t.Fatalf("finish after optional critic: phase=%s err=%v", w.State(), err)
	}
}

func TestCoordinatorDispatchGuideKeepsStaticPeersTogether(t *testing.T) {
	t.Parallel()
	for _, optional := range []bool{true, false} {
		t.Run(fmt.Sprintf("optional=%t", optional), func(t *testing.T) {
			c := newTestCoordinator(t)
			w := &runtimeWorkflow{enabled: true, state: PhaseVerify}
			c.phaseWorkflow = w
			c.session.ContractTasks = []TaskDef{
				{ID: "make", Agent: "worker", Phase: PhaseVerify, Optional: optional},
				{ID: "check", Agent: "worker", Phase: PhaseVerify, Optional: optional, DependsOnContracts: []string{"make"}, OnFailureContract: "make"},
				{ID: "audit", Agent: "worker", Phase: PhaseVerify, Optional: optional, DependsOnContracts: []string{"check"}},
				{ID: "other", Agent: "worker", Phase: PhaseVerify, Optional: true},
			}
			for _, task := range c.session.ContractTasks {
				w.addPhaseContractHint(task)
			}
			guide := c.dispatchGuide()
			label := "Required batch together: "
			if optional {
				label = "Optional batch (dispatch all members together): "
			}
			if !strings.Contains(guide, label+`contract_id="audit" agent="worker" + contract_id="check" agent="worker" + contract_id="make" agent="worker"`) {
				t.Fatalf("split batch: %s", guide)
			}
			groups := phaseDispatchGroups(c.session, w.phaseContractHints[w.state])
			if len(groups) != 2 {
				t.Fatalf("unexpected groups %v", groups)
			}
			for _, group := range groups {
				var tasks []TaskDef
				for _, h := range group {
					tasks = append(tasks, TaskDef{ContractID: h.ID})
				}
				if err := bindStaticContractEdges(c.session, tasks); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCoordinatorDispatchGuideWaitsForEveryWorksetChild(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	w := &runtimeWorkflow{enabled: true, state: PhaseExecute}
	c.phaseWorkflow = w
	c.session.ContractTasks = []TaskDef{
		{ID: "collect", Agent: "worker", Phase: PhaseExecute, Optional: true},
		{ID: "check", Agent: "worker", Phase: PhaseExecute, Optional: true, FanOut: &FanOutSpec{SourceArtifact: FactRef{TaskID: "collect", Artifact: "parts"}}},
		{ID: "close", Agent: "worker", Phase: PhaseExecute, Optional: true, EvidenceInventory: &EvidenceInventorySpec{Contracts: []string{"collect", "check"}}},
	}
	for _, task := range c.session.ContractTasks {
		w.addPhaseContractHint(task)
	}
	receipt := &WorksetExpansionReceipt{WorksetID: "parts", ItemCount: 2, Children: map[string]string{"a": "2", "b": "3"}}
	success := &TaskResult{Status: TaskResultStatusSuccess}
	producer := &TaskResult{Status: TaskResultStatusSuccess, Artifacts: []ArtifactRef{{ID: "manifest", Description: "parts"}}}
	items := []*TodoItem{{ID: "1", ContractID: "collect", Status: TaskDone, TypedResult: producer}}
	for _, key := range []string{"a", "b"} {
		items = append(items, &TodoItem{ID: receipt.Children[key], ContractID: "check", Status: TaskDone, TypedResult: success,
			WorksetBinding: &WorksetBinding{WorksetID: receipt.WorksetID, ItemKey: key}, WorksetReceipt: receipt})
	}
	for _, tc := range []struct {
		name   string
		count  int
		status TaskStatus
		want   bool
	}{
		{"missing", 2, TaskPending, false},
		{"pending", 3, TaskPending, false},
		{"accepted", 3, TaskDone, true},
	} {
		items[2].Status = tc.status
		c.taskTracker.TodoList().Restore(items[:tc.count])
		guide := c.dispatchGuide()
		if strings.Contains(guide, `contract_id="close"`) != tc.want {
			t.Errorf("%s child: %s", tc.name, guide)
		}
	}
}
