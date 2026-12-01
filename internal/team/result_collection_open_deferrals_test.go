package team

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
)

func TestResultCollectionWorkflowRecoveryReleasesUndispatchedPeersInOpenPhase(t *testing.T) {
	t.Parallel()
	for _, restart := range []string{"after_acceptance", "after_first_release", "changed_occurrence", "changed_phase", "started_pending_peer", "deferred_again"} {
		t.Run(restart, func(t *testing.T) {
			c, first, ctx, receipt := resultCollectionTaskFixture(t, "http://127.0.0.1:1/v1", false, func(spec *TodoSpec) {
				spec.Phase, spec.ContractID = PhaseVerify, "review"
			}, func(c *Coordinator) {
				c.session.Config.Workflow = agent.WorkflowConfig{Phases: []string{"prepare", "verify"}}
				c.session.Config.Policies.AllowPhaseSkip = true
				c.session.ContractTasks = []TaskDef{
					{ID: "prepare", Agent: "worker", Phase: PhasePrepare},
					{ID: "review", Agent: "worker", Phase: PhaseVerify},
					{ID: "peer", Agent: "worker", Phase: PhaseVerify},
				}
				var err error
				c.phaseWorkflow, err = newRuntimeWorkflow(c.session)
				if err != nil {
					t.Fatal(err)
				}
				c.SetSessionData(NewSession())
			})
			spec := TodoSpec{
				Agent: first.Agent, Phase: PhaseVerify, ContractID: "peer", SideEffect: SideEffectNone,
				Model: receipt.Model, ExecutionTarget: receipt.ExecutionTarget, ExecutionTopology: first.ExecutionTopology,
			}
			second := admitOpenWorkflowFixtureTask(t, c, ctx, spec, "second finished worker")
			if err := c.CommitTaskTransition(ctx, second.ID, TaskPending, TaskInProgress, "working", "", nil); err != nil {
				t.Fatal(err)
			}
			if err := c.phaseWorkflow.restore(PhaseVerify, map[Phase]PhaseResult{
				PhasePrepare: {Status: PhaseStatusSuccess},
			}, "", NewRetryState()); err != nil {
				t.Fatal(err)
			}
			sources := []*TodoItem{first, second}
			var originals []*ResultCollectionCheckpoint
			for _, source := range sources {
				originals = append(originals, blockWorkflowCollectionRecovery(t, c, source.ID, receipt))
			}
			deferred := []*TodoItem{
				admitOpenWorkflowFixtureTask(t, c, ctx, spec, "first undispatched peer"),
				admitOpenWorkflowFixtureTask(t, c, ctx, spec, "second undispatched peer"),
			}
			for _, item := range deferred {
				c.PersistFailureWithClassAndStatus(item.Agent, item.Desc, item.ID, dispatchDeferredDetail, NeedsHuman, FailurePolicy, TaskBlocked)
				if !collectionDispatchDeferred(c.todoItemByID(item.ID), first) {
					t.Fatal("fixture did not record a deferred first dispatch")
				}
			}
			pending := admitOpenWorkflowFixtureTask(t, c, ctx, spec, "ordinary pending worker")
			c.saveCheckpoint()
			var pendingBeforeRepair *TodoItem
			for index, source := range sources {
				c = reopenCollectedWorkflowCoordinator(t, c)
				if c.phaseWorkflow.State() != PhaseVerify {
					t.Fatal("cold resume lost its open phase")
				}
				if index == 0 {
					pendingBeforeRepair = cloneTodoItem(c.todoItemByID(pending.ID))
				}
				assessment, err := c.AssessResultCollectionRecovery(t.Context(), source.ID)
				if err != nil || assessment.Disposition != RecoveryCommitLocal || assessment.ContinuesWorkflow ||
					!slices.Equal(assessment.DeferredDispatch, []string{deferred[0].ID, deferred[1].ID}) {
					t.Fatalf("repair assessment=%+v error=%v", assessment, err)
				}
				acceptOpenWorkflowFixtureCollection(t, c, source.ID, originals[index])
				c = reopenCollectedWorkflowCoordinator(t, c)
				if index == 1 && restart == "changed_phase" {
					if err := c.emitWorkflowStateChange(newWorkflowStateChangedPayload(PhaseDone, nil, nil)); err != nil {
						t.Fatal(err)
					}
					assertOpenWorkflowStopsOnInvalidRelease(t, c, deferred[1].ID)
					return
				}
				if index == 1 && restart == "started_pending_peer" {
					if err := c.CommitTaskTransition(t.Context(), pending.ID, TaskPending, TaskInProgress, "started", "", nil); err != nil {
						t.Fatal(err)
					}
					if err := c.CommitTaskTransition(t.Context(), pending.ID, TaskInProgress, TaskPending, "interrupted", "", map[string]any{"reset_for_resume": true}); err != nil {
						t.Fatal(err)
					}
					c = reopenCollectedWorkflowCoordinator(t, c)
					if err := c.reconcileRecoveredWorkflow(t.Context()); err != nil {
						t.Fatal(err)
					}
					for _, item := range deferred {
						if c.todoItemByID(item.ID).Status != TaskBlocked {
							t.Fatal("an interrupted sibling was mistaken for never-started work")
						}
					}
					return
				}
				if index == 1 && restart == "changed_occurrence" {
					items := c.taskTracker.TodoList().Items()
					changed := cloneTodoItem(todoItemByID(items, deferred[0].ID))
					changed.OccurrenceRevision++
					items[slices.IndexFunc(items, func(item *TodoItem) bool { return item.ID == changed.ID })] = changed
					c.taskTracker.TodoList().restoreWorkflowCycle(items, 0)
					assertOpenWorkflowStopsOnInvalidRelease(t, c, deferred[1].ID)
					return
				}
				if index == 1 && restart == "after_first_release" {
					metadata := map[string]any{"reset_for_resume": true, "release_deferred_dispatch": true}
					if err := c.CommitTaskTransition(t.Context(), deferred[0].ID, TaskBlocked, TaskPending, collectionDispatchResumeDetail, "", metadata); err != nil {
						t.Fatal(err)
					}
					c = reopenCollectedWorkflowCoordinator(t, c)
				}
				if err := c.reconcileRecoveredWorkflow(t.Context()); err != nil {
					t.Fatal(err)
				}
				for _, item := range deferred {
					got := c.todoItemByID(item.ID)
					if index == 0 && got.Status != TaskBlocked || index == 1 && !collectionDispatchRequeued(got) {
						t.Fatalf("after repair %d, deferred peer %s has status %s", index+1, item.ID, got.Status)
					}
				}
				if c.phaseWorkflow.State() != PhaseVerify || !sameResumeTaskEvidence(pendingBeforeRepair, c.todoItemByID(pending.ID)) {
					t.Fatal("release changed the open phase or ordinary pending work")
				}
			}
			c = reopenCollectedWorkflowCoordinator(t, c)
			for _, item := range deferred {
				if !collectionDispatchRequeued(c.todoItemByID(item.ID)) {
					t.Fatal("cold replay lost the first dispatch release")
				}
			}
			if restart == "deferred_again" {
				assertOpenWorkflowRequiresFreshDeferralGrant(t, c, deferred[0].ID, spec, receipt)
			}
		})
	}
}

func assertOpenWorkflowStopsOnInvalidRelease(t *testing.T, c *Coordinator, id string) {
	t.Helper()
	worker := scriptWorker(textTurn("must not dispatch an unverified occurrence"))
	c.workerAgentOverride = worker
	count, err := c.ResumeInterruptedTasks(WithSessionResume(t.Context()))
	if count != 0 || !errors.Is(err, errCoordinatorFatal) || worker.Calls() != 0 || c.todoItemByID(id).Status != TaskBlocked {
		t.Fatalf("stale release did not stop resume: count=%d calls=%d error=%v", count, worker.Calls(), err)
	}
}

func acceptOpenWorkflowFixtureCollection(t *testing.T, c *Coordinator, id string, original *ResultCollectionCheckpoint) {
	t.Helper()
	c.executionRunID = "repair-" + id
	repair := WithResultOnlyRepair(t.Context(), id)
	if err := c.authorizeOperatorResultRepair(repair); err != nil {
		t.Fatal(err)
	}
	worker := scriptWorker(textTurn("must never repeat work"))
	c.workerAgentOverride = worker
	if _, err := c.executeTask(WithSessionResume(t.Context()), taskDefFromTodoItem(c.todoItemByID(id)), id); err != nil {
		t.Fatal(err)
	}
	done := c.todoItemByID(id)
	collection := currentResultCollection(done)
	if done.Status != TaskDone || worker.Calls() != 0 || collection.Work != original.Work ||
		collection.TurnsUsed != original.TurnsUsed {
		t.Fatal("result repair repeated the work or changed its receipt")
	}
}

func assertOpenWorkflowRequiresFreshDeferralGrant(t *testing.T, c *Coordinator, id string, spec TodoSpec, receipt ExecutionReceipt) {
	t.Helper()
	item := c.todoItemByID(id)
	c.PersistFailureWithClassAndStatus(item.Agent, item.Desc, id, dispatchDeferredDetail, NeedsHuman, FailurePolicy, TaskBlocked)
	c = reopenCollectedWorkflowCoordinator(t, c)
	if err := c.reconcileRecoveredWorkflow(t.Context()); err != nil || c.todoItemByID(id).Status != TaskBlocked {
		t.Fatalf("earlier grant affected a later deferred occurrence: %v", err)
	}
	source := admitOpenWorkflowFixtureTask(t, c, t.Context(), spec, "new finished worker")
	if err := c.CommitTaskTransition(t.Context(), source.ID, TaskPending, TaskInProgress, "working", "", nil); err != nil {
		t.Fatal(err)
	}
	original := blockWorkflowCollectionRecovery(t, c, source.ID, receipt)
	c = reopenCollectedWorkflowCoordinator(t, c)
	assessment, err := c.AssessResultCollectionRecovery(t.Context(), source.ID)
	if err != nil || assessment.Disposition != RecoveryCommitLocal || !slices.Equal(assessment.DeferredDispatch, []string{id}) {
		t.Fatalf("fresh deferral assessment=%+v error=%v", assessment, err)
	}
	acceptOpenWorkflowFixtureCollection(t, c, source.ID, original)
	c = reopenCollectedWorkflowCoordinator(t, c)
	if err := c.reconcileRecoveredWorkflow(t.Context()); err != nil || !collectionDispatchRequeued(c.todoItemByID(id)) {
		t.Fatalf("fresh grant did not release a newly deferred first dispatch: %v", err)
	}
}

func admitOpenWorkflowFixtureTask(t *testing.T, c *Coordinator, ctx context.Context, spec TodoSpec, description string) *TodoItem {
	t.Helper()
	spec.Desc = description
	ids := c.taskTracker.TodoList().ReserveIDs(1)
	projection, err := taskOccurrenceProjectionFromSpec(spec, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.admitTaskOccurrence(ctx, projection, ids[0], 1); err != nil {
		t.Fatal(err)
	}
	created, err := c.CommitTaskCreationResolved(ctx, []TodoSpec{spec}, ids)
	if err != nil {
		t.Fatal(err)
	}
	return created[0]
}
