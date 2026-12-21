package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
)

// TestIsolatedTwoWritersLocalPassCombinedFailRepro establishes the offline
// baseline repro at main SHA d95c901d: two isolated writers editing disjoint
// files each pass their own local verifier and apply to the canonical subject
// root, while a combined contract check on the subject root fails.
func TestIsolatedTwoWritersLocalPassCombinedFailRepro(t *testing.T) {
	fx := newIsolatedTeamFixture(t, func(c *Coordinator) fantasy.Agent {
		return &isolatedEditAgent{
			c: c,
			edit: func(root, goal string, _ int) error {
				switch {
				case strings.Contains(goal, "api contract"):
					return os.WriteFile(filepath.Join(root, "api.txt"), []byte("v2\n"), 0o644)
				case strings.Contains(goal, "caller contract"):
					return os.WriteFile(filepath.Join(root, "caller.txt"), []byte("expects=v1\n"), 0o644)
				default:
					return fmt.Errorf("unexpected goal: %s", goal)
				}
			},
		}
	})
	fx.write(t, "api.txt", "v1\n")
	fx.write(t, "caller.txt", "expects=v1\n")

	tasks := []TaskDef{
		{
			Agent:      "worker",
			Goal:       "update api contract",
			SideEffect: SideEffectWorkspaceWrite,
			Verify:     "grep -qx 'v2' api.txt",
		},
		{
			Agent:      "worker",
			Goal:       "update caller contract",
			SideEffect: SideEffectWorkspaceWrite,
			Verify:     "grep -qx 'expects=v1' caller.txt",
		},
	}

	if _, err := fx.c.ExecuteTasks(context.Background(), tasks); err != nil {
		t.Fatalf("ExecuteTasks: %v", err)
	}
	if got := fx.read(t, "api.txt"); got != "v2\n" {
		t.Fatalf("api.txt = %q, want %q", got, "v2\n")
	}
	if got := fx.read(t, "caller.txt"); got != "expects=v1\n" {
		t.Fatalf("caller.txt = %q, want %q", got, "expects=v1\n")
	}

	// Both local verifiers passed and applied; combined compatibility check fails.
	apiVal := strings.TrimSpace(fx.read(t, "api.txt"))
	callerExpect := strings.TrimPrefix(strings.TrimSpace(fx.read(t, "caller.txt")), "expects=")
	if apiVal == callerExpect {
		t.Fatalf("expected combined compatibility mismatch, got api=%q caller_expects=%q", apiVal, callerExpect)
	}
}

// TestIsolatedWorkspacePhasePreflightRejectionRepro establishes the offline
// baseline repro at main SHA d95c901d: isolated worker workspaces cannot be
// combined with a phase workflow during team preflight validation.
func TestIsolatedWorkspacePhasePreflightRejectionRepro(t *testing.T) {
	session := &TeamSession{
		Config: agent.TeamConfig{
			Name:            "isolated-phase-repro",
			WorkerWorkspace: isolatedSpec(),
			Workflow: agent.WorkflowConfig{
				Phases: []string{"implement"},
			},
		},
		Agents: map[string]*agent.AgentDef{
			"worker": {
				Name:       "worker",
				Role:       "worker",
				Tools:      "view,write,edit",
				SideEffect: string(SideEffectWorkspaceWrite),
				Generation: agent.GenerationParams{Model: "primary"},
			},
		},
	}
	err := validateTeamWorkerWorkspaces(session)
	if err == nil {
		t.Fatal("expected validateTeamWorkerWorkspaces to reject isolated + phase workflow")
	}
	if !strings.Contains(err.Error(), workspaceIsolationUnsupportedCode) {
		t.Fatalf("error %q missing %q", err.Error(), workspaceIsolationUnsupportedCode)
	}
	if !strings.Contains(err.Error(), "phase workflow") {
		t.Fatalf("error %q does not explain phase workflow rejection", err.Error())
	}
}

// TestWorkItemOwnershipThreeWorkersSingleOwner verifies that when 3 workers
// race to claim the same writer work item, exactly one becomes the valid owner.
func TestWorkItemOwnershipThreeWorkersSingleOwner(t *testing.T) {
	c := newTestCoordinator(t)
	binding, err := c.admittedWorkItemBinding(TaskDef{
		Agent:      "worker",
		SideEffect: SideEffectWorkspaceWrite,
		WorkItem: &WorkItemBinding{
			WorkItemID:    "item-shared-writer",
			OwnershipMode: WorkItemOwnershipWriter,
			Deliverable:   "pkg/foo.go",
		},
	})
	if err != nil {
		t.Fatalf("admittedWorkItemBinding: %v", err)
	}

	reg := c.workItemOwnershipRegistry()
	start := make(chan struct{})
	var wg sync.WaitGroup
	type outcome struct {
		lease WorkItemLease
		err   error
	}
	outcomes := make([]outcome, 3)

	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			lease, claimErr := reg.Claim(WorkItemClaimRequest{
				RunID:              "run-test",
				BranchID:           "main",
				Binding:            binding,
				OwnerAgent:         fmt.Sprintf("worker-%d", idx),
				TaskID:             fmt.Sprintf("task-%d", idx),
				Attempt:            1,
				OccurrenceRevision: 1,
			})
			outcomes[idx] = outcome{lease: lease, err: claimErr}
		}(i)
	}
	close(start)
	wg.Wait()

	var winners []WorkItemLease
	var alreadyOwned int
	for _, o := range outcomes {
		if o.err == nil {
			winners = append(winners, o.lease)
		} else if errors.Is(o.err, ErrWorkItemAlreadyOwned) {
			alreadyOwned++
		} else {
			t.Fatalf("unexpected claim error: %v", o.err)
		}
	}
	if len(winners) != 1 || alreadyOwned != 2 {
		t.Fatalf("winners=%d alreadyOwned=%d, want 1 and 2", len(winners), alreadyOwned)
	}
	active, ok := reg.ActiveOwner("item-shared-writer")
	if !ok {
		t.Fatal("expected active owner")
	}
	if !sameWorkItemLease(active, winners[0]) {
		t.Fatalf("active owner %+v != winner %+v", active, winners[0])
	}
}

// TestWorkItemOwnershipDifferentItemsParallelAndClaimsEnforced verifies that
// distinct work items execute truly in parallel when resource claims do not
// overlap, while overlapping resource claims still serialize across distinct
// work item IDs.
func TestWorkItemOwnershipDifferentItemsParallelAndClaimsEnforced(t *testing.T) {
	t.Run("distinct_items_parallel", func(t *testing.T) {
		var arrived atomic.Int32
		bothArrived := make(chan struct{})
		fx := newIsolatedTeamFixture(t, func(c *Coordinator) fantasy.Agent {
			return &isolatedEditAgent{
				c: c,
				edit: func(root, goal string, _ int) error {
					if arrived.Add(1) == 2 {
						close(bothArrived)
					}
					select {
					case <-bothArrived:
					case <-time.After(3 * time.Second):
						return fmt.Errorf("tasks did not run in parallel for %s", goal)
					}
					name := "a.txt"
					if strings.Contains(goal, "item B") {
						name = "b.txt"
					}
					return os.WriteFile(filepath.Join(root, name), []byte("ok\n"), 0o644)
				},
			}
		})
		tasks := []TaskDef{
			{
				Agent:      "worker",
				Goal:       "write item A",
				SideEffect: SideEffectWorkspaceWrite,
				WorkItem: &WorkItemBinding{
					WorkItemID:    "item-a",
					OwnershipMode: WorkItemOwnershipWriter,
					Deliverable:   "a.txt",
				},
			},
			{
				Agent:      "worker",
				Goal:       "write item B",
				SideEffect: SideEffectWorkspaceWrite,
				WorkItem: &WorkItemBinding{
					WorkItemID:    "item-b",
					OwnershipMode: WorkItemOwnershipWriter,
					Deliverable:   "b.txt",
				},
			},
		}
		if _, err := fx.c.ExecuteTasks(context.Background(), tasks); err != nil {
			t.Fatalf("ExecuteTasks: %v", err)
		}
		if fx.read(t, "a.txt") != "ok\n" || fx.read(t, "b.txt") != "ok\n" {
			t.Fatalf("expected both outputs written concurrently")
		}
	})

	t.Run("overlapping_resource_claims_enforced", func(t *testing.T) {
		var active, maxActive atomic.Int32
		fx := newIsolatedTeamFixture(t, func(c *Coordinator) fantasy.Agent {
			return &isolatedEditAgent{
				c: c,
				edit: func(root, goal string, _ int) error {
					cur := active.Add(1)
					for {
						prev := maxActive.Load()
						if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer active.Add(-1)
					time.Sleep(40 * time.Millisecond)
					return os.WriteFile(filepath.Join(root, "shared.txt"), []byte(goal+"\n"), 0o644)
				},
			}
		})
		// Distinct WorkItemIDs with overlapping parallel claims are rejected at preflight.
		parallelTasks := []TaskDef{
			{
				Agent:      "worker",
				Goal:       "first writer",
				SideEffect: SideEffectWorkspaceWrite,
				Resources:  []ResourceClaim{{Resource: "shared/api", Mode: ResourceWrite}},
				WorkItem: &WorkItemBinding{
					WorkItemID:    "item-x",
					OwnershipMode: WorkItemOwnershipWriter,
				},
			},
			{
				Agent:      "worker",
				Goal:       "second writer",
				SideEffect: SideEffectWorkspaceWrite,
				Resources:  []ResourceClaim{{Resource: "shared/api", Mode: ResourceWrite}},
				WorkItem: &WorkItemBinding{
					WorkItemID:    "item-y",
					OwnershipMode: WorkItemOwnershipWriter,
				},
			},
		}
		if _, err := fx.c.ExecuteTasks(context.Background(), parallelTasks); err == nil || !strings.Contains(err.Error(), "resource claims conflict") {
			t.Fatalf("expected resource claims conflict error for parallel distinct work items, got %v", err)
		}
		// Ordered tasks with overlapping claims execute serially without overlap.
		orderedTasks := []TaskDef{
			parallelTasks[0],
			{
				Agent:      "worker",
				Goal:       "second writer ordered",
				SideEffect: SideEffectWorkspaceWrite,
				DependsOn:  []int{0},
				Resources:  []ResourceClaim{{Resource: "shared/api", Mode: ResourceWrite}},
				WorkItem: &WorkItemBinding{
					WorkItemID:    "item-y",
					OwnershipMode: WorkItemOwnershipWriter,
				},
			},
		}
		if _, err := fx.c.ExecuteTasks(context.Background(), orderedTasks); err != nil {
			t.Fatalf("ExecuteTasks ordered overlapping claims: %v", err)
		}
		if got := maxActive.Load(); got != 1 {
			t.Fatalf("max concurrent writers on overlapping claim = %d, want 1", got)
		}
	})
}

// TestWorkItemOwnershipReassignFencesStaleSubmitAndRelease verifies that after
// reassignment, the old owner's delayed submission and lease release are both
// rejected without affecting the new owner's lease or result.
func TestWorkItemOwnershipReassignFencesStaleSubmitAndRelease(t *testing.T) {
	c := newTestCoordinator(t)
	binding, err := c.admittedWorkItemBinding(TaskDef{
		Agent:      "worker",
		SideEffect: SideEffectWorkspaceWrite,
		WorkItem: &WorkItemBinding{
			WorkItemID:    "item-fenced",
			OwnershipMode: WorkItemOwnershipWriter,
		},
	})
	if err != nil {
		t.Fatalf("admittedWorkItemBinding: %v", err)
	}
	reg := c.workItemOwnershipRegistry()

	// Seed a Todo via the canonical creation API and open an occurrence controller for owner A.
	ids := c.taskTracker.TodoList().ReserveIDs(1)
	items, err := c.CommitTaskCreationResolved(context.Background(), []TodoSpec{{
		Agent:      "worker",
		Desc:       "write fenced item",
		Goal:       "write fenced item",
		SideEffect: SideEffectWorkspaceWrite,
		WorkItem:   binding,
	}}, ids)
	if err != nil || len(items) != 1 {
		t.Fatalf("CommitTaskCreationResolved: items=%d err=%v", len(items), err)
	}
	todoID := items[0].ID
	oldIdentity := submitResultRuntimeIdentity{
		RunID: "run-test", TaskID: todoID, Attempt: 1, Agent: "worker", OccurrenceRevision: 1, DispatchID: "dispatch-a",
	}
	if err := c.activateTaskDispatch(oldIdentity); err != nil {
		t.Fatalf("activateTaskDispatch: %v", err)
	}

	leaseA, err := reg.Claim(WorkItemClaimRequest{
		RunID: "run-test", BranchID: c.activeBranchID(), Binding: binding,
		OwnerAgent: "worker", TaskID: todoID, Attempt: 1, OccurrenceRevision: 1, DispatchID: "dispatch-a",
	})
	if err != nil {
		t.Fatalf("Claim A: %v", err)
	}

	// Reassign to owner B with a higher fence token.
	leaseB, err := reg.Reassign(WorkItemClaimRequest{
		RunID: "run-test", BranchID: c.activeBranchID(), Binding: binding,
		OwnerAgent: "worker", TaskID: "task-b", Attempt: 2, OccurrenceRevision: 2, DispatchID: "dispatch-b",
	})
	if err != nil {
		t.Fatalf("Reassign B: %v", err)
	}
	if leaseB.FenceToken <= leaseA.FenceToken {
		t.Fatalf("expected fence B (%d) > fence A (%d)", leaseB.FenceToken, leaseA.FenceToken)
	}

	// Old owner's delayed Submit is rejected.
	if err := reg.Submit(leaseA, &TaskResult{Summary: "stale"}, true); !errors.Is(err, ErrWorkItemLeaseStale) {
		t.Fatalf("stale Submit err = %v, want ErrWorkItemLeaseStale", err)
	}
	// Old owner's beginTaskResultSubmission is rejected by fencing.
	if _, err := c.beginTaskResultSubmission(oldIdentity); !errors.Is(err, errTaskResultStale) {
		t.Fatalf("stale beginTaskResultSubmission err = %v, want errTaskResultStale", err)
	}
	// Old owner's delayed Release is rejected and leaves owner B active.
	if err := reg.Release(leaseA); !errors.Is(err, ErrWorkItemLeaseStale) {
		t.Fatalf("stale Release err = %v, want ErrWorkItemLeaseStale", err)
	}
	active, ok := reg.ActiveOwner("item-fenced")
	if !ok || !sameWorkItemLease(active, leaseB) {
		t.Fatalf("expected owner B active after stale release, got ok=%v lease=%+v", ok, active)
	}

	// New owner's Submit and Release succeed.
	if err := reg.Submit(leaseB, &TaskResult{Summary: "fresh"}, true); err != nil {
		t.Fatalf("fresh Submit: %v", err)
	}
	if err := reg.Release(leaseB); err != nil {
		t.Fatalf("fresh Release: %v", err)
	}
	res, fence, ok := reg.LatestResult("item-fenced")
	if !ok || res.Summary != "fresh" || fence != leaseB.FenceToken {
		t.Fatalf("latest result = (%v, %d, %v), want (fresh, %d, true)", res, fence, ok, leaseB.FenceToken)
	}
}

// TestWorkItemOwnershipReadOnlyJudgeAndRevisionAllowed verifies that read-only
// exploration, multi-model/multi-task JUDGE, and legitimate revisions are not
// falsely rejected as duplicate writers.
func TestWorkItemOwnershipReadOnlyJudgeAndRevisionAllowed(t *testing.T) {
	var calls atomic.Int32
	fx := newIsolatedTeamFixture(t, func(c *Coordinator) fantasy.Agent {
		return scriptWorker(scriptedTurn{
			stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				calls.Add(1)
				todoID, _ := ctx.Value(todoIDKey{}).(string)
				resp, err := (&submitResultTool{coordinator: c, todoID: todoID}).Run(ctx, fantasy.ToolCall{
					Name:  submitResultToolName,
					Input: `{"status":"success","summary":"completed"}`,
				})
				if err != nil {
					return nil, err
				}
				if resp.IsError {
					return nil, errors.New(resp.Content)
				}
				return textAgentResult("completed"), nil
			},
		})
	})
	c := fx.c
	// Run two read_only exploration tasks and two judge tasks for the same work item.
	tasks := []TaskDef{
		{
			Agent:      "worker",
			Goal:       "explore item alpha path 1",
			SideEffect: SideEffectNone,
			WorkItem:   &WorkItemBinding{WorkItemID: "alpha", OwnershipMode: WorkItemOwnershipReadOnly},
		},
		{
			Agent:      "worker",
			Goal:       "explore item alpha path 2",
			SideEffect: SideEffectNone,
			WorkItem:   &WorkItemBinding{WorkItemID: "alpha", OwnershipMode: WorkItemOwnershipReadOnly},
		},
		{
			Agent:      "worker",
			Goal:       "judge item alpha view 1",
			SideEffect: SideEffectNone,
			WorkItem:   &WorkItemBinding{WorkItemID: "alpha", OwnershipMode: WorkItemOwnershipJudge},
		},
		{
			Agent:      "worker",
			Goal:       "judge item alpha view 2",
			SideEffect: SideEffectNone,
			WorkItem:   &WorkItemBinding{WorkItemID: "alpha", OwnershipMode: WorkItemOwnershipJudge},
		},
	}
	if _, err := c.ExecuteTasks(context.Background(), tasks); err != nil {
		t.Fatalf("ExecuteTasks read_only/judge: %v", err)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("read_only + judge calls = %d, want 4", got)
	}

	// Writer completes item alpha, then a legitimate revision executes.
	writer := []TaskDef{
		{
			Agent:      "worker",
			Goal:       "write item alpha",
			SideEffect: SideEffectWorkspaceWrite,
			WorkItem:   &WorkItemBinding{WorkItemID: "alpha", OwnershipMode: WorkItemOwnershipWriter},
		},
	}
	if _, err := c.ExecuteTasks(context.Background(), writer); err != nil {
		t.Fatalf("ExecuteTasks writer: %v", err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("calls after writer = %d, want 5", got)
	}
	rev := []TaskDef{
		{
			Agent:      "worker",
			Goal:       "revise item alpha",
			SideEffect: SideEffectWorkspaceWrite,
			WorkItem: &WorkItemBinding{
				WorkItemID:    "alpha",
				OwnershipMode: WorkItemOwnershipRevision,
				Revision:      1,
				RevisionOf:    "v0",
			},
		},
	}
	if _, err := c.ExecuteTasks(context.Background(), rev); err != nil {
		t.Fatalf("ExecuteTasks revision: %v", err)
	}
	if got := calls.Load(); got != 6 {
		t.Fatalf("calls after revision = %d, want 6", got)
	}
}

// TestWorkItemOwnershipDuplicateDispatchNoSecondSideEffect verifies that
// duplicate writer dispatch in the same batch or a subsequent round executes
// the worker side effect at most once.
func TestWorkItemOwnershipDuplicateDispatchNoSecondSideEffect(t *testing.T) {
	var sideEffects atomic.Int32
	fx := newIsolatedTeamFixture(t, func(c *Coordinator) fantasy.Agent {
		return scriptWorker(scriptedTurn{
			stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				sideEffects.Add(1)
				todoID, _ := ctx.Value(todoIDKey{}).(string)
				resp, err := (&submitResultTool{coordinator: c, todoID: todoID}).Run(ctx, fantasy.ToolCall{
					Name:  submitResultToolName,
					Input: `{"status":"success","summary":"written once"}`,
				})
				if err != nil {
					return nil, err
				}
				if resp.IsError {
					return nil, errors.New(resp.Content)
				}
				return textAgentResult("written once"), nil
			},
		})
	})
	c := fx.c

	batch := []TaskDef{
		{
			Agent:      "worker",
			Goal:       "write beta",
			SideEffect: SideEffectWorkspaceWrite,
			WorkItem:   &WorkItemBinding{WorkItemID: "beta", OwnershipMode: WorkItemOwnershipWriter},
		},
		{
			Agent:      "worker",
			Goal:       "write beta duplicate in batch",
			SideEffect: SideEffectWorkspaceWrite,
			WorkItem:   &WorkItemBinding{WorkItemID: "beta", OwnershipMode: WorkItemOwnershipWriter},
		},
	}
	_, _ = c.ExecuteTasks(context.Background(), batch)
	if got := sideEffects.Load(); got != 1 {
		t.Fatalf("sideEffects after same-batch duplicate = %d, want 1", got)
	}

	// Second round re-dispatch for the same completed writer work item.
	second := []TaskDef{
		{
			Agent:      "worker",
			Goal:       "write beta again",
			SideEffect: SideEffectWorkspaceWrite,
			WorkItem:   &WorkItemBinding{WorkItemID: "beta", OwnershipMode: WorkItemOwnershipWriter},
		},
	}
	_, _ = c.ExecuteTasks(context.Background(), second)
	if got := sideEffects.Load(); got != 1 {
		t.Fatalf("sideEffects after cross-round duplicate = %d, want 1", got)
	}
}

// TestWorkItemOwnershipLegacyReplayAndDigestCompatibility verifies that tasks
// without WorkItem preserve their exact decisionOccurrenceInputDigest and legacy
// task_created events without work_item replay cleanly, while new events with
// work_item round-trip all frozen fields.
func TestWorkItemOwnershipLegacyReplayAndDigestCompatibility(t *testing.T) {
	legacy := TaskOccurrenceProjection{
		ID:         "todo-1",
		Agent:      "worker",
		Goal:       "legacy task",
		SideEffect: SideEffectNone,
	}
	d1, err := decisionOccurrenceInputDigest(legacy)
	if err != nil {
		t.Fatalf("decisionOccurrenceInputDigest(legacy): %v", err)
	}
	// Verify JSON encoding omits work_item when nil.
	rawLegacy, err := json.Marshal(TodoItem{ID: "todo-1", Agent: "worker", Goal: "legacy task"})
	if err != nil {
		t.Fatalf("marshal legacy TodoItem: %v", err)
	}
	if strings.Contains(string(rawLegacy), "work_item") {
		t.Fatalf("legacy TodoItem JSON unexpectedly contains work_item: %s", rawLegacy)
	}
	// Verify round-trip digest stability.
	d2, err := decisionOccurrenceInputDigest(legacy)
	if err != nil || d1 != d2 {
		t.Fatalf("digest mismatch: %q vs %q (err=%v)", d1, d2, err)
	}

	// Replay legacy task_created event without work_item.
	legacyPayload := json.RawMessage(`{"id":"todo-1","agent":"worker","goal":"legacy task","status":"pending"}`)
	legacyTodos := ReduceToTodoList([]RunEvent{{
		ID: "evt-1", RunID: "run-legacy", Type: string(EventTaskCreated), TaskID: "todo-1", Payload: legacyPayload,
	}})
	if len(legacyTodos) != 1 || legacyTodos[0].WorkItem != nil {
		t.Fatalf("legacy replay todos = %+v, want 1 todo with nil WorkItem", legacyTodos)
	}

	// Round-trip new task_created event with full frozen WorkItemBinding.
	c := newTestCoordinator(t)
	binding, err := c.admittedWorkItemBinding(TaskDef{
		Agent:            "worker",
		ContractID:       "impl",
		ContractHash:     "abc123",
		ContractRevision: 2,
		Verify:           "go test ./...",
		SideEffect:       SideEffectWorkspaceWrite,
		WorkItem: &WorkItemBinding{
			WorkItemID:     "item-rt",
			OwnershipMode:  WorkItemOwnershipWriter,
			Deliverable:    "internal/team/foo.go",
			BaselineDigest: "base-sha",
			Dependencies: []WorkItemDependency{
				{WorkItemID: "dep-b", TaskID: "todo-b", Digest: "db"},
				{WorkItemID: "dep-a", TaskID: "todo-a", Digest: "da"},
			},
		},
	})
	if err != nil {
		t.Fatalf("admittedWorkItemBinding: %v", err)
	}
	if len(binding.Dependencies) != 2 || binding.Dependencies[0].WorkItemID != "dep-a" {
		t.Fatalf("expected sorted dependencies, got %+v", binding.Dependencies)
	}
	if binding.VerificationDigest == "" || binding.Digest == "" {
		t.Fatalf("expected verification and binding digests populated: %+v", binding)
	}

	payloadMap := map[string]any{
		"id":        "todo-2",
		"agent":     "worker",
		"goal":      "bound task",
		"status":    "pending",
		"work_item": binding,
	}
	rawNew, err := json.Marshal(payloadMap)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	newTodos := ReduceToTodoList([]RunEvent{{
		ID: "evt-1", RunID: "run-new", Type: string(EventTaskCreated), TaskID: "todo-2", Payload: rawNew,
	}})
	if len(newTodos) != 1 || newTodos[0].WorkItem == nil {
		t.Fatalf("new replay missing WorkItem: %+v", newTodos)
	}
	got := newTodos[0].WorkItem
	if err := validateWorkItemBinding(got); err != nil {
		t.Fatalf("replayed WorkItem invalid: %v", err)
	}
	if got.WorkItemID != binding.WorkItemID || got.Digest != binding.Digest || got.Deliverable != binding.Deliverable ||
		got.BaselineDigest != binding.BaselineDigest || got.VerificationDigest != binding.VerificationDigest {
		t.Fatalf("replayed WorkItem %+v != original %+v", got, binding)
	}
}

// TestWorkItemOwnershipWriterSubmitAcceptedAfterInPlaceRetry verifies that the
// owner of a writer lease can still submit after an in-place retry bumps the
// occurrence revision, and that the retried dispatch writes exactly once.
func TestWorkItemOwnershipWriterSubmitAcceptedAfterInPlaceRetry(t *testing.T) {
	var calls atomic.Int32
	fx := newIsolatedTeamFixture(t, func(c *Coordinator) fantasy.Agent {
		return scriptWorker(scriptedTurn{
			stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				if calls.Add(1) == 1 {
					return nil, errors.New("transient provider failure")
				}
				todoID, _ := ctx.Value(todoIDKey{}).(string)
				resp, err := (&submitResultTool{coordinator: c, todoID: todoID}).Run(ctx, fantasy.ToolCall{
					Name:  submitResultToolName,
					Input: `{"status":"success","summary":"written after retry"}`,
				})
				if err != nil {
					return nil, err
				}
				if resp.IsError {
					return nil, errors.New(resp.Content)
				}
				return textAgentResult("written after retry"), nil
			},
		})
	})

	_, err := fx.c.ExecuteTasks(context.Background(), []TaskDef{{
		Agent:      "worker",
		Goal:       "write alpha",
		SideEffect: SideEffectWorkspaceWrite,
		MaxRetries: 1,
		WorkItem:   &WorkItemBinding{WorkItemID: "alpha", OwnershipMode: WorkItemOwnershipWriter},
	}})
	if err != nil {
		t.Fatalf("writer submission after in-place retry: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("worker invocations = %d, want 2 (one failed attempt, one accepted submission)", got)
	}
}

// TestWorkItemOwnershipFenceAllowsRuntimeAttemptRestart pins the fencing
// contract: a lease claimed for a re-dispatched occurrence accepts the same
// task's runtime identity even though its in-dispatch attempt counter restarts
// at 1, while identities from a revoked occurrence revision or another task
// stay fenced.
func TestWorkItemOwnershipFenceAllowsRuntimeAttemptRestart(t *testing.T) {
	c := newTestCoordinator(t)
	binding, err := c.admittedWorkItemBinding(TaskDef{
		Agent:      "worker",
		SideEffect: SideEffectWorkspaceWrite,
		WorkItem:   &WorkItemBinding{WorkItemID: "item-retried", OwnershipMode: WorkItemOwnershipWriter},
	})
	if err != nil {
		t.Fatalf("admittedWorkItemBinding: %v", err)
	}
	reg := c.workItemOwnershipRegistry()
	if _, err := reg.Claim(WorkItemClaimRequest{
		RunID: "run-test", BranchID: c.activeBranchID(), Binding: binding,
		OwnerAgent: "worker", TaskID: "task-a", Attempt: 2, OccurrenceRevision: 2, DispatchID: "dispatch-b",
	}); err != nil {
		t.Fatalf("Claim re-dispatched occurrence: %v", err)
	}

	identity := submitResultRuntimeIdentity{RunID: "run-test", TaskID: "task-a", Attempt: 1, Agent: "worker", OccurrenceRevision: 2}
	if err := reg.ValidateTaskOccurrence(binding.WorkItemID, identity); err != nil {
		t.Fatalf("runtime attempt restart rejected: %v", err)
	}
	identity.OccurrenceRevision = 1
	if err := reg.ValidateTaskOccurrence(binding.WorkItemID, identity); !errors.Is(err, ErrWorkItemLeaseStale) {
		t.Fatalf("revoked occurrence revision err = %v, want ErrWorkItemLeaseStale", err)
	}
	identity.OccurrenceRevision = 2
	identity.TaskID = "task-b"
	if err := reg.ValidateTaskOccurrence(binding.WorkItemID, identity); !errors.Is(err, ErrWorkItemLeaseStale) {
		t.Fatalf("foreign task err = %v, want ErrWorkItemLeaseStale", err)
	}
}

// TestWorkItemOwnershipVerifierLoopReclaimsWriterAfterReset is the regression
// for a review finding: a writer completes, its verifier fails and on_failure
// routes the wave back to the writer, and the coordinator resets that writer
// occurrence in place (commitTaskResetForRetry keeps the task ID and advances
// its occurrence revision). The registry still records the binding as
// completed by that same task, and Claim used to reject the authorized repair
// as a duplicate delegation, so the writer could never run again. The
// duplicate rejection must stay reserved for another task claiming a
// completed work item.
func TestWorkItemOwnershipVerifierLoopReclaimsWriterAfterReset(t *testing.T) {
	var writerRuns, verifierRuns atomic.Int32
	fx := newIsolatedTeamFixture(t, func(c *Coordinator) fantasy.Agent {
		return scriptWorker(scriptedTurn{
			stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				todoID, _ := ctx.Value(todoIDKey{}).(string)
				item := c.todoItemByID(todoID)
				if item == nil {
					return nil, fmt.Errorf("missing todo item for dispatch %q", todoID)
				}
				if strings.Contains(item.Goal, "verify") {
					verifierRuns.Add(1)
					// The first verifier occurrence reports a genuine
					// semantic rejection, so the DAG has to route on_failure
					// back to the writer; the loop only passes once the
					// writer has run again.
					status, summary := "failed", "verification rejected the submitted change"
					if writerRuns.Load() >= 2 {
						status, summary = "success", "verification passed"
					}
					resp, err := (&submitResultTool{coordinator: c, todoID: todoID}).Run(ctx, fantasy.ToolCall{
						Name:  submitResultToolName,
						Input: fmt.Sprintf(`{"status":%q,"summary":%q}`, status, summary),
					})
					if err != nil {
						return nil, err
					}
					if resp.IsError {
						return nil, errors.New(resp.Content)
					}
					return textAgentResult(summary), nil
				}
				writerRuns.Add(1)
				resp, err := (&submitResultTool{coordinator: c, todoID: todoID}).Run(ctx, fantasy.ToolCall{
					Name:  submitResultToolName,
					Input: `{"status":"success","summary":"wrote the work item"}`,
				})
				if err != nil {
					return nil, err
				}
				if resp.IsError {
					return nil, errors.New(resp.Content)
				}
				return textAgentResult("wrote the work item"), nil
			},
		})
	})

	writer := TaskDef{
		Agent:      "worker",
		Goal:       "write the work item",
		SideEffect: SideEffectWorkspaceWrite,
		WorkItem:   &WorkItemBinding{WorkItemID: "beta", OwnershipMode: WorkItemOwnershipWriter},
	}
	verifier := TaskDef{
		Agent:      "worker",
		Goal:       "verify the work item",
		DependsOn:  []int{0},
		OnFailure:  intPtr(0),
		MaxRetries: 1,
	}
	_, runErr := fx.c.ExecuteTasks(context.Background(), []TaskDef{writer, verifier})
	items := fx.c.taskTracker.TodoList().Items()
	if len(items) != 2 {
		t.Fatalf("tracked items = %d, want 2", len(items))
	}
	if got := writerRuns.Load(); got != 2 {
		t.Fatalf("writer runs = %d, want 2 (initial writer plus the on_failure repair); run error: %v", got, runErr)
	}
	if got := verifierRuns.Load(); got < 2 {
		t.Fatalf("verifier runs = %d, want at least 2 (rejected occurrence plus re-verification)", got)
	}
	for _, item := range items {
		if item.Status != TaskDone {
			t.Fatalf("task %s (%s) status = %s detail=%q, want done; run error: %v", item.ID, item.Goal, item.Status, item.Detail, runErr)
		}
		if item.FailureEvent != nil {
			t.Fatalf("task %s (%s) kept failure %+v after the repaired loop", item.ID, item.Goal, item.FailureEvent)
		}
	}
	if items[0].Retries < 1 {
		t.Fatalf("writer retries = %d, want at least 1 reset for the on_failure repair", items[0].Retries)
	}
}
