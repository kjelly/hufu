package team

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

// semSlot wraps an optionally-nil concurrency-limiting channel so callers can
// acquire/release a provider-scoped semaphore the same way as the team-wide
// one, without special-casing "provider has no configured max-concurrent".
type semSlot struct {
	ch       chan struct{}
	released bool
}

// budgetAdmissionError is emitted when a task was queued behind a concurrency
// permit and the run budget expired before that permit became available. It is
// distinct from a provider or local tool failure: the task was never invoked.
type budgetAdmissionError struct {
	reason           string
	wallClock        bool
	reviewReserve    bool
	pauseLowPriority bool
	hardBoundary     bool
	// fromStep marks a refusal raised by a model step admission, after the
	// worker opened its attempt. Dispatch and start-time refusals leave the
	// occurrence unentered; only a step refusal has to be handed back for
	// resume instead of failing the occurrence that never called a provider.
	fromStep bool
}

func (e budgetAdmissionError) Error() string {
	if e.reason == "" {
		return "task admission refused after run budget was exhausted"
	}
	return "task admission refused after run budget was exhausted: " + e.reason
}

func isBudgetAdmissionError(err error) bool {
	_, ok := err.(budgetAdmissionError)
	return ok
}

// isStepBudgetRefusal reports a model-step refusal raised after the worker
// opened its attempt. A DAG scheduler hands such an occurrence back to pending
// for resume, so the worker's terminal postcondition must leave it for that
// policy instead of failing the attempt first.
func isStepBudgetRefusal(err error) bool {
	refusal, ok := err.(budgetAdmissionError)
	return ok && refusal.fromStep
}

// schedulerOwnsStepRefusal reports whether a model-step refusal belongs to a
// dispatch that has a scheduler to restore its occurrence. Only DAG-dispatched
// work carries a dispatch admission; a direct-agent invocation or a standalone
// executeTask caller has no scheduler, so its refusal keeps the ordinary
// terminal failure instead of stranding the occurrence in progress.
func schedulerOwnsStepRefusal(ctx context.Context, err error) bool {
	return isStepBudgetRefusal(err) && dispatchAdmissionFromContext(ctx) != nil
}

// budgetAdmissionErrorFor reports the run budget's refusal at a task start.
// The check counts usage and in-flight model steps; a dispatch hold estimates
// work that has not started, so it never refuses a task that makes no model
// call of its own. Wall-clock exhaustion is the same refusal everywhere.
func budgetAdmissionErrorFor(c *Coordinator) error {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return nil
	}
	elapsed := owner.runBudgetElapsed()
	if exceeded, reason := owner.admissionExceeded(elapsed); exceeded {
		limit := owner.Limits().MaxWallClock
		return budgetAdmissionError{reason: reason, wallClock: limit > 0 && elapsed > limit}
	}
	return nil
}

// acquireSem blocks until a slot on ch is available or ctx is done. A nil ch
// (no limit configured) is always immediately available.
func acquireSem(ctx context.Context, ch chan struct{}) (semSlot, error) {
	if err := tools.AcquireTaskResource(ctx, ch); err != nil {
		return semSlot{}, err
	}
	return semSlot{ch: ch}, nil
}

// acquireSemUnmanaged is only for task-slot re-entry. Yielding that same lease
// recursively would deadlock the task capacity controller.
func acquireSemUnmanaged(ctx context.Context, ch chan struct{}) (semSlot, error) {
	if ch == nil {
		return semSlot{}, nil
	}
	select {
	case ch <- struct{}{}:
		return semSlot{ch: ch}, nil
	case <-ctx.Done():
		return semSlot{}, ctx.Err()
	}
}

// tryAcquireSem reserves a scheduler slot without creating a goroutine that
// waits for capacity. This keeps the ready queue deterministic and bounded:
// only tasks that own a slot are promoted to in-progress scheduler state.
func tryAcquireSem(ch chan struct{}) (semSlot, bool) {
	if ch == nil {
		return semSlot{}, true
	}
	select {
	case ch <- struct{}{}:
		return semSlot{ch: ch}, true
	default:
		return semSlot{}, false
	}
}

func (s *semSlot) release() {
	if s.ch != nil && !s.released {
		<-s.ch
		s.released = true
	}
}

// dagScheduler executes one delegation round's tasks as a DAG: depends_on
// edges gate readiness, concurrency is bounded by the coordinator's
// max-concurrent semaphore, identical in-flight tasks are deduplicated, and
// on_failure edges form bounded retry loops (a failed task resets its target
// ancestor and everything that transitively depends on it).
//
// All mutable scheduler state is owned by the goroutine that calls run();
// task goroutines communicate back exclusively through eventCh, so none of it
// needs locking. The only shared structures are the inflight dedup map (its
// own mutex) and the semaphore channel.
type dagScheduler struct {
	coord       *Coordinator
	tasks       []TaskDef
	todoItems   []*TodoItem
	envelopes   []TaskExecutionEnvelope
	duplicates  map[int]bool // batch indices flagged as duplicate delegations
	budgetDrain bool
	// wrapUpOnly restricts dispatch to required review after an in-progress
	// non-review step hit the DAG wrap-up boundary. The refused task and other
	// non-review work stay pending for resume until required review settles.
	wrapUpOnly   bool
	wrapUpReason string

	states      []TaskStatus
	pendingFrom int // scheduler-local lower bound; no pending task precedes it
	retries     []int
	// criterionRetryUsed is a run-scoped circuit breaker for progress routing.
	// criterionRetryCounts tracks retries charged to each target task so a
	// group of matching tasks cannot reset one another indefinitely.
	criterionRetryUsed   int
	criterionRetryBudget int
	criterionRetryCounts []int
	results              []agentTaskResult
	needsReset           []bool
	pendingRemediation   map[int]*RemediationContext
	revDeps              [][]int // revDeps[i] lists the tasks that depend on i
	eventCh              chan agentTaskResult
	inProgress           int
	activeResources      map[int][]ResourceClaim
	workItemLeases       map[int]WorkItemLease
	teamSlots            map[int]*taskCapacity
	// dispatchHolds are the token reservations of in-flight tasks. They are
	// scheduler-local and rebuilt on resume, never persisted.
	dispatchHolds   map[int]*dispatchAdmission
	capacityWake    chan struct{}
	running         bool
	dispatchStopped bool

	inflightMu sync.Mutex
	inflight   map[string]chan agentTaskResult
	sem        chan struct{}
}

func newDAGScheduler(c *Coordinator, tasks []TaskDef, todoItems []*TodoItem, envelopes []TaskExecutionEnvelope, duplicates map[int]bool) (*dagScheduler, error) {
	if err := validateTaskExecutionEnvelopes(tasks, todoItems, envelopes); err != nil {
		return nil, err
	}
	var sem chan struct{}
	if c != nil && c.teamConcurrencyLimit() > 0 {
		sem = make(chan struct{}, c.teamConcurrencyLimit())
	}
	s := &dagScheduler{
		coord:                c,
		tasks:                tasks,
		todoItems:            todoItems,
		envelopes:            make([]TaskExecutionEnvelope, len(envelopes)),
		duplicates:           duplicates,
		budgetDrain:          c.canDrainWorksetQueue(todoItems),
		states:               make([]TaskStatus, len(tasks)),
		retries:              make([]int, len(tasks)),
		criterionRetryBudget: maxCriterionRetryBudget(tasks),
		criterionRetryCounts: make([]int, len(tasks)),
		results:              make([]agentTaskResult, len(tasks)),
		needsReset:           make([]bool, len(tasks)),
		revDeps:              make([][]int, len(tasks)),
		eventCh:              make(chan agentTaskResult, len(tasks)),
		inflight:             make(map[string]chan agentTaskResult),
		activeResources:      make(map[int][]ResourceClaim),
		workItemLeases:       make(map[int]WorkItemLease),
		teamSlots:            make(map[int]*taskCapacity),
		capacityWake:         make(chan struct{}, 1),
		sem:                  sem,
	}
	for i := range envelopes {
		s.envelopes[i] = cloneTaskExecutionEnvelope(envelopes[i])
	}
	for i := range s.states {
		s.states[i] = TaskPending
	}
	for j, t := range tasks {
		for _, dep := range t.DependsOn {
			if dep >= 0 && dep < len(tasks) && dep != j {
				s.revDeps[dep] = append(s.revDeps[dep], j)
			}
		}
	}
	return s, nil
}

func maxCriterionRetryBudget(tasks []TaskDef) int {
	// Two bounded remediation passes per task are enough to permit a repair
	// handoff while guaranteeing that criterion routing cannot become an
	// unbounded alternate retry loop.
	budget := len(tasks) * 2
	if budget < 1 {
		return 1
	}
	return budget
}

// run launches ready tasks and processes completion events until the DAG
// drains, then marks tasks stranded by failed dependencies. The returned
// slice is indexed by task position in the input batch.
func (s *dagScheduler) run(ctx context.Context) ([]agentTaskResult, error) {
	s.running = true
	s.dispatchStopped = false
	defer func() { s.running = false }()
	if err := ctx.Err(); err != nil {
		s.dispatchStopped = true
		if s.inProgress > 0 {
			s.drainInProgress()
		}
		return nil, err
	}
	s.launchReady(ctx)
	for s.inProgress > 0 {
		// Prefer cancellation over a completion that is already buffered. A
		// completion can otherwise make handleEvent launch a dependent task
		// after the run has been cancelled.
		if err := ctx.Err(); err != nil {
			s.dispatchStopped = true
			s.drainInProgress()
			return nil, err
		}
		select {
		case <-s.capacityWake:
			s.launchReady(ctx)
		case res := <-s.eventCh:
			if err := ctx.Err(); err != nil {
				s.dispatchStopped = true
				s.settleDrainedResult(res)
				s.drainInProgress()
				return nil, err
			}
			s.handleEvent(ctx, res)
		case <-ctx.Done():
			// A task goroutine owns its terminal cleanup and canonical status
			// transitions. Returning immediately would let it keep writing into
			// the run workspace after ExecuteTasks has returned, racing callers'
			// cleanup (and potentially closing resources before its final event).
			s.dispatchStopped = true
			s.drainInProgress()
			return nil, ctx.Err()
		}
	}
	s.markStranded()
	s.recordResumableOutcomes()
	return s.results, nil
}

// drainInProgress waits for every task already admitted by launchReady. It
// deliberately skips retry and dependency routing after cancellation.
// Each runTask has already committed its own canonical task outcome before it
// sends this completion event; the scheduler only needs to release its local
// bookkeeping before returning control to ExecuteTasks.
func (s *dagScheduler) drainInProgress() {
	for s.inProgress > 0 {
		res := <-s.eventCh
		s.settleDrainedResult(res)
	}
}

func (s *dagScheduler) settleDrainedResult(res agentTaskResult) {
	if res.err != nil {
		// Keep cancellation from skipping the canonical failure projection
		// normally performed by handleEvent. Checkpoint control is a
		// lifecycle transition rather than a task failure, so it remains
		// untouched while scheduler/provider errors are terminalized.
		if _, checkpointStopped := asCheckpointControlError(res.err); !checkpointStopped && s.coord != nil && !s.shouldDeferBudgetError(res.err) {
			s.coord.terminalizeTaskErrorIfUnresolved(res.todoID, res.err)
		}
	}
	s.releaseInProgress(res)
}

func (s *dagScheduler) draining() bool {
	return s.coord.workflowDispatchDraining()
}

func (s *dagScheduler) shouldDeferBudgetError(err error) bool {
	return s.budgetDrain && isBudgetAdmissionError(err)
}

// deferStepBudgetRefusal hands a model-step refusal back to a run whose
// scheduler was not constructed in drain mode. The worker made no provider
// call and the ledger rejects the same estimate on every retry, so failing the
// occurrence would consume retries and overwrite a resumable attempt. The
// occurrence returns to pending and the run stops with a resumable token
// cutoff; dispatch and start-time refusals keep their terminal budget failure.
func (s *dagScheduler) deferStepBudgetRefusal(ctx context.Context, result agentTaskResult) bool {
	budget, ok := result.err.(budgetAdmissionError)
	if !ok || !budget.fromStep || s.coord == nil || result.todoID == "" {
		return false
	}
	if s.states[result.idx] != TaskInProgress {
		return false
	}
	if err := s.coord.prepareInterruptedTaskForResume(ctx, result.todoID, budget.reason); err != nil {
		log.Printf("dagScheduler: restore task %s for resume: %v", result.todoID, err)
		return false
	}
	s.releaseInProgress(result)
	s.restoreState(result.idx, TaskPending)
	s.applyRefusalStopPolicy(ctx, result, budget)
	return true
}

// applyRefusalStopPolicy stops dispatching after a refused task returned to
// pending. A non-review refusal that still leaves the review reserve available
// first lets any ready required review run; otherwise the run reports a
// resumable token cutoff.
func (s *dagScheduler) applyRefusalStopPolicy(ctx context.Context, result agentTaskResult, budget budgetAdmissionError) {
	if budget.reviewReserve && dispatchPriorityForTask(s.tasks[result.idx]) != dispatchPriorityReview {
		s.wrapUpOnly = true
		s.wrapUpReason = budget.reason
		s.launchReady(ctx)
		return
	}
	s.coord.startWorkflowBudgetDrain(budget.reason)
}

func (s *dagScheduler) deferWorksetBudgetAdmission(ctx context.Context, result agentTaskResult) bool {
	if !s.shouldDeferBudgetError(result.err) {
		return false
	}
	budget := result.err.(budgetAdmissionError)
	// A dispatch refusal never starts the worker; a step refusal arrives from a
	// worker that already opened its attempt but made no provider call. Return
	// that occurrence to pending before releasing its slot so the run can
	// resume it without consuming a retry or overwriting the attempt receipt.
	if s.states[result.idx] == TaskInProgress && result.todoID != "" {
		if err := s.coord.prepareInterruptedTaskForResume(ctx, result.todoID, budget.reason); err != nil {
			log.Printf("dagScheduler: restore task %s for resume: %v", result.todoID, err)
			return false
		}
	}
	s.releaseInProgress(result)
	s.restoreState(result.idx, TaskPending)
	// A non-review step that refused at the work ceiling still has the review
	// reserve available to required review/verification, including when that
	// task was low priority and already in progress: it is restored to pending
	// for resume instead of being paused after possible side effects. A review
	// step is not retried here: wrapUpOnly cannot skip that same ready task, so
	// re-dispatching it would repeat the refusal.
	s.applyRefusalStopPolicy(ctx, result, budget)
	return true
}

func (s *dagScheduler) releaseInProgress(res agentTaskResult) {
	if slot, ok := s.teamSlots[res.idx]; ok {
		slot.release()
		delete(s.teamSlots, res.idx)
	}
	if hold, ok := s.dispatchHolds[res.idx]; ok {
		s.coord.releaseDispatch(hold)
		delete(s.dispatchHolds, res.idx)
	}
	if lease, ok := s.workItemLeases[res.idx]; ok {
		if res.err == nil && s.coord != nil {
			_ = s.coord.workItemOwnershipRegistry().Submit(lease, s.coord.GetTaskResult(res.todoID), true)
		}
		if s.coord != nil {
			_ = s.coord.workItemOwnershipRegistry().Release(lease)
		}
		delete(s.workItemLeases, res.idx)
	}
	s.inProgress--
	delete(s.activeResources, res.idx)
}

// advancePendingFrom consumes a known non-pending index only at the
// frontier. A resource- or dependency-blocked task must pin the scan.
func (s *dagScheduler) advancePendingFrom(i int) {
	if i == s.pendingFrom {
		s.pendingFrom++
	}
}

func (s *dagScheduler) rewindPendingFrom(i int) {
	s.pendingFrom = min(s.pendingFrom, i)
}

// restoreState mirrors a committed reset or checkpoint in the local scan.
func (s *dagScheduler) restoreState(i int, status TaskStatus) {
	s.states[i] = status
	if status == TaskPending {
		s.rewindPendingFrom(i)
	}
}

// pauseLowPriorityDispatch transitions an unstarted low-priority task from
// pending to paused via the canonical task transition API so ready required
// review work is not starved by budget degradation.
func (s *dagScheduler) pauseLowPriorityDispatch(ctx context.Context, idx int, refusal budgetAdmissionError) bool {
	item := s.todoItems[idx]
	if item == nil {
		return false
	}
	if s.coord != nil {
		if err := s.coord.CommitTaskTransition(ctx, item.ID, TaskPending, TaskPaused, refusal.reason, "", nil); err != nil {
			log.Printf("dagScheduler: pause low-priority task %s failed: %v", item.ID, err)
			return false
		}
	}
	s.states[idx] = TaskPaused
	s.results[idx] = agentTaskResult{agentName: s.tasks[idx].Agent, todoID: item.ID, task: s.taskDesc(idx), err: refusal, idx: idx}
	s.advancePendingFrom(idx)
	if s.coord != nil {
		s.coord.report(s.coord.newEvent("todos_updated").withTodos(s.coord.taskTracker.TodoList().Items()))
	}
	return true
}

type dispatchRefusalAction int

const (
	dispatchRefusalProceed dispatchRefusalAction = iota
	dispatchRefusalContinue
	dispatchRefusalSkipModels
	dispatchRefusalReturn
)

// handleDispatchRefusal resolves a refused dispatch admission: pausing
// low-priority tasks when budget degrades, deferring non-review tasks while the
// review reserve remains so required review can still run, or stopping the loop.
func (s *dagScheduler) handleDispatchRefusal(ctx context.Context, idx int, teamSlot semSlot, refusal error, deferredWrapUp **budgetAdmissionError) dispatchRefusalAction {
	if refusal == nil {
		return dispatchRefusalProceed
	}
	budgetErr, isBudget := refusal.(budgetAdmissionError)
	if isBudget && budgetErr.pauseLowPriority && (budgetErr.hardBoundary || s.inProgress == 0) {
		teamSlot.release()
		if s.pauseLowPriorityDispatch(ctx, idx, budgetErr) {
			return dispatchRefusalContinue
		}
		return dispatchRefusalReturn
	}
	if s.inProgress > 0 {
		teamSlot.release()
		if isBudget && budgetErr.reviewReserve {
			return dispatchRefusalContinue
		}
		if isBudget && !budgetErr.hardBoundary {
			return dispatchRefusalSkipModels
		}
		return dispatchRefusalReturn
	}
	if !s.budgetDrain {
		return dispatchRefusalProceed
	}
	teamSlot.release()
	if isBudget && budgetErr.reviewReserve {
		if *deferredWrapUp == nil {
			copied := budgetErr
			*deferredWrapUp = &copied
		}
		return dispatchRefusalContinue
	}
	reason := refusal.Error()
	if isBudget {
		reason = budgetErr.reason
	}
	s.coord.startWorkflowBudgetDrain(reason)
	return dispatchRefusalReturn
}

// dispatchHalted reports whether the scheduler must stop launching tasks
// because the workflow stopped or started draining, or the run is shutting
// down.
func (s *dagScheduler) dispatchHalted(ctx context.Context) bool {
	return s.dispatchStopped || s.draining() || (s.running && ctx.Err() != nil)
}

// launchReady starts pending tasks whose dependencies are all done, in input
// order, up to the configured team concurrency limit. Tasks beyond that limit
// remain pending in both scheduler and durable projections until a slot opens.
func (s *dagScheduler) launchReady(ctx context.Context) {
	if s.dispatchHalted(ctx) {
		return
	}
	var deferredWrapUpRefusal *budgetAdmissionError
	skipModels := false
	for i := s.pendingFrom; i < len(s.tasks); i++ {
		if s.dispatchHalted(ctx) {
			return
		}
		if s.states[i] != TaskPending {
			s.advancePendingFrom(i)
			continue
		}
		if s.wrapUpOnly && dispatchPriorityForTask(s.tasks[i]) != dispatchPriorityReview {
			continue
		}
		if skipModels && s.coord.dispatchUsesModelOutput(s.tasks[i]) {
			continue
		}
		if !s.readyToLaunch(i) {
			continue
		}
		if s.resourceConflict(i) {
			continue
		}
		if s.budgetDrain {
			// A sibling's live reservation may be released. Let it settle
			// before treating token exhaustion as a resumable cutoff.
			if budget, exceeded := budgetAdmissionErrorFor(s.coord).(budgetAdmissionError); exceeded && (budget.wallClock || s.inProgress == 0) {
				s.coord.startWorkflowBudgetDrain(budget.reason)
				return
			}
		}
		t := s.tasks[i]
		if blocked, disposition := s.coord.antiThrashingDispatchBlock(t, s.todoItems[i]); blocked {
			s.blockDispatch(i, disposition)
			s.advancePendingFrom(i)
			continue
		}
		teamSlot, acquired := tryAcquireSem(s.sem)
		if !acquired {
			return
		}
		if s.dispatchHalted(ctx) {
			teamSlot.release()
			return
		}
		// Reserve the run budget for a model worker before the task becomes
		// in-progress. Native actions take no hold and keep the ordinary
		// start-time check. A refusal leaves nothing reserved: the team slot
		// goes back and the task stays pending in input order until a running
		// task settles its hold. With nothing running there is nothing left to
		// wait for, so the task is started only to report the refusal through
		// the ordinary budget path.
		admission := s.coord.admitDispatch(t, s.taskDesc(i))
		if admission != nil {
			switch s.handleDispatchRefusal(ctx, i, teamSlot, admission.refusal, &deferredWrapUpRefusal) {
			case dispatchRefusalSkipModels:
				// Keep the refused task at the frontier. Only tasks needing
				// no hold may pass it until the next scan.
				skipModels = true
				continue
			case dispatchRefusalContinue:
				continue
			case dispatchRefusalReturn:
				return
			}
		}
		if admission != nil {
			if s.dispatchHolds == nil {
				s.dispatchHolds = make(map[int]*dispatchAdmission)
			}
			s.dispatchHolds[i] = admission
		}

		var (
			claimedLease    WorkItemLease
			hasClaimedLease bool
		)
		if item := s.todoItems[i]; item != nil && item.WorkItem != nil && !s.duplicates[i] {
			claimReq := WorkItemClaimRequest{
				RunID:              s.coord.executionRunID,
				BranchID:           s.coord.activeBranchID(),
				Binding:            item.WorkItem,
				OwnerAgent:         t.Agent,
				TaskID:             item.ID,
				Attempt:            item.Retries + 1,
				OccurrenceRevision: item.OccurrenceRevision,
				DispatchID:         item.DispatchID,
			}
			lease, claimErr := s.coord.workItemOwnershipRegistry().Claim(claimReq)
			if claimErr != nil {
				teamSlot.release()
				s.coord.releaseDispatch(admission)
				if s.dispatchHolds != nil {
					delete(s.dispatchHolds, i)
				}
				desc := s.taskDesc(i)
				s.coord.PersistFailureWithClass(t.Agent, desc, item.ID, s.coord.FailureDetail(claimErr, FailureSourceError), RetryNone, FailureContract)
				s.states[i] = TaskError
				s.results[i] = agentTaskResult{agentName: t.Agent, todoID: item.ID, task: desc, err: claimErr, idx: i}
				s.advancePendingFrom(i)
				continue
			}
			claimedLease = lease
			hasClaimedLease = true
			if s.workItemLeases == nil {
				s.workItemLeases = make(map[int]WorkItemLease)
			}
			s.workItemLeases[i] = lease
		}

		s.states[i] = TaskInProgress
		s.advancePendingFrom(i)
		s.inProgress++
		s.activeResources[i] = slices.Clone(s.envelopes[i].ResourceScope.Claims)
		capacity := &taskCapacity{parent: ctx, slot: teamSlot, wake: s.capacityWake}
		s.teamSlots[i] = capacity
		taskCtx := withDispatchAdmission(tools.WithTaskCapacity(ctx, capacity), admission)
		if hasClaimedLease {
			taskCtx = withWorkItemLease(taskCtx, claimedLease)
		}
		go s.runTask(taskCtx, t, s.todoItems[i].ID, i, s.duplicates[i])
	}
	if s.wrapUpOnly && s.inProgress == 0 {
		s.coord.startWorkflowBudgetDrain(s.wrapUpReason)
		return
	}
	if deferredWrapUpRefusal != nil && s.inProgress == 0 && s.budgetDrain {
		s.coord.startWorkflowBudgetDrain(deferredWrapUpRefusal.reason)
	}
}

// handleEvent applies one task completion to the scheduler state and launches
// any tasks that became ready as a result.
func (s *dagScheduler) handleEvent(ctx context.Context, res agentTaskResult) {
	c := s.coord
	idx := res.idx
	if idx < 0 || idx >= len(s.tasks) {
		s.inProgress--
		return
	}
	if s.deferWorksetBudgetAdmission(ctx, res) {
		return
	}
	if s.deferStepBudgetRefusal(ctx, res) {
		return
	}
	if s.draining() {
		s.settleDrainedResult(res)
		s.results[idx] = res
		if item := c.todoItemByID(res.todoID); item != nil {
			s.restoreState(idx, item.Status)
		}
		return
	}
	s.releaseInProgress(res)

	// A reset wave swept this task while it was still running: discard the
	// stale result and re-queue the task.
	if s.needsReset[idx] {
		s.needsReset[idx] = false
		s.states[idx] = TaskError // no longer in flight; lets resetTask apply
		if err := s.resetTaskWithRemediation(ctx, idx, "reset by DAG retry", s.pendingRemediation[idx]); err != nil {
			return
		}
		delete(s.pendingRemediation, idx)
		c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
		s.launchReady(ctx)
		return
	}
	if outcome, checkpointStopped := asCheckpointControlError(res.err); checkpointStopped {
		s.results[idx] = res
		current := todoItemByID(c.taskTracker.TodoList().Items(), res.todoID)
		if current == nil {
			s.states[idx] = TaskError
			return
		}
		s.restoreState(idx, current.Status)
		if outcome.Action == CheckpointReplan || outcome.Action == CheckpointEscalate {
			s.restoreState(idx, TaskPending)
			s.launchReady(ctx)
		}
		return
	}
	if res.err != nil {
		// The scheduler's result is local coordination state. Reconcile every
		// non-stale error with the canonical todo before applying DAG routing so
		// early failures (semaphore/provider/preflight) cannot strand an
		// in_progress task for the finalizer to overwrite synthetically.
		c.terminalizeTaskErrorIfUnresolved(res.todoID, res.err)
	}
	if isBudgetAdmissionError(res.err) {
		s.results[idx] = res
		s.states[idx] = TaskError
		// Continue draining pending siblings so each is explicitly accounted
		// for by the same budget boundary; none may reach executeTask.
		s.launchReady(ctx)
		return
	}

	if _, blocked := isCapabilityBlockedError(res.err); blocked {
		s.results[idx] = res
		s.states[idx] = TaskBlocked
		// A finished task frees its slot and resource claims, and settles
		// the tasks ordered after it. Its own dependents stay pending until
		// markStranded blocks them.
		s.launchReady(ctx)
		return
	}

	if res.err == nil {
		s.results[idx] = res
		s.states[idx] = TaskDone
		s.coord.forgetRecoveredFailures(res.todoID)
		// Reuse the completed worker's criterion evaluation. Cached and
		// sidecar completions can still need their initial evaluation here.
		if s.routeNoProgressCriterionRetry(ctx, idx) {
			return
		}
		s.launchReady(ctx)
		return
	}

	s.states[idx] = TaskError
	res.failedCriteria = s.coord.failedCriteriaForTask(s.tasks[idx])
	s.results[idx] = res
	if workflow := c.phaseWorkflow; workflow != nil && s.tasks[idx].Action != nil {
		if item := c.todoItemByID(res.todoID); item != nil && workflow.permitActionRetry(s.tasks[idx], item.Retries, res.err) {
			s.retries[idx]++
			c.report(c.newEvent("step").withMessage(fmt.Sprintf("retrying structured action %q after transient provider failure", s.tasks[idx].Action.Type)))
			if err := s.resetTask(ctx, idx, "retrying transient structured action failure"); err != nil {
				return
			}
			c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
			s.launchReady(ctx)
			return
		}
	}
	// An explicit failure edge owns this failure's routing, class allowlist,
	// retry budget, and remediation evidence. Criterion routing must not
	// preempt it or provide another route after it is denied or exhausted.
	if s.tasks[idx].OnFailure == nil && s.routeCriterionRetry(ctx, idx, res.failedCriteria) {
		return
	}
	maxRetries := s.tasks[idx].MaxRetries
	if s.coord.phaseWorkflow != nil {
		maxRetries = s.coord.phaseWorkflow.repairRetryLimit(maxRetries)
	}
	if s.tasks[idx].OnFailure == nil || s.retries[idx] >= maxRetries {
		s.launchReady(ctx)
		return
	}
	if classes := s.tasks[idx].OnFailureClasses; len(classes) > 0 {
		if class := effectiveFailureClassForTodo(s.todoItems[idx]); !failureClassAllowed(class, classes) {
			// This failure class is not authorized to reset the on_failure
			// ancestor wave (spec.md §10.2): only a genuine semantic
			// verification/review/final-gate rejection may reset an
			// upstream task. This is a single, uniform check against the
			// canonicalized class (effectiveFailureClassForTodo) — a
			// complete, honest worker self-report of failure is
			// canonicalized to FailureSemanticRejection up front, so it
			// never bypasses the allowlist via a separate OR condition; the
			// team's on-failure-classes simply has to name that class too.
			//
			// But not every non-authorized class should be retried in place
			// either. selfHealEligible reuses this task's own already-
			// persisted RetryDisposition (disposition.go's DecideRecovery)
			// rather than re-deriving eligibility from TaskFailureClass in a
			// second, independently-maintained mapping — retrying here would
			// grant a second, DAG-level retry cycle the task's own inner
			// attempt loop (coordinator_task_run.go) already decided against
			// for exactly this failure.
			if !selfHealEligible(s.todoItems[idx]) {
				c.report(c.newEvent("step").withMessage(fmt.Sprintf("task %q failed with class %q; not retrying in place (fail-closed per spec.md §10.1) and not resetting task %q", s.tasks[idx].Agent, class, s.tasks[*s.tasks[idx].OnFailure].Agent)))
				s.launchReady(ctx)
				return
			}
			s.retries[idx]++
			c.report(c.newEvent("step").withMessage(fmt.Sprintf("task %q failed with non-semantic class %q; retrying in place instead of resetting task %q (retry %d/%d)", s.tasks[idx].Agent, class, s.tasks[*s.tasks[idx].OnFailure].Agent, s.retries[idx], maxRetries)))
			if err := s.resetTask(ctx, idx, fmt.Sprintf("retrying same task after %s failure class; on_failure reset suppressed", class)); err != nil {
				return
			}
			c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
			s.launchReady(ctx)
			return
		}
	}
	if s.coord.phaseWorkflow != nil && !s.coord.phaseWorkflow.permitRepairRetry(s.tasks[idx], res.err) {
		c.report(c.newEvent("step").withMessage(fmt.Sprintf("repair retry for task %q blocked by failure-signature limit", s.tasks[idx].Agent)))
		s.launchReady(ctx)
		return
	}
	s.retries[idx]++
	if next := c.escalateTaskModelForRetry(s.tasks[idx]); next != "" {
		c.report(c.newEvent("step").withMessage(fmt.Sprintf("escalating task %q to model %s for DAG retry", s.tasks[idx].Agent, next)))
		s.tasks[idx].Model = next
	}
	targetIdx := *s.tasks[idx].OnFailure
	c.report(c.newEvent("step").withMessage(fmt.Sprintf("DAG loop triggered: task %q failed, jumping back to task %q (retry %d/%d)", s.tasks[idx].Agent, s.tasks[targetIdx].Agent, s.retries[idx], maxRetries)))
	// Commit the source evidence with the target reset, without mutating the
	// live occurrence before the durable transition succeeds.
	var remediation *RemediationContext
	if targetIdx != idx {
		remediation = buildRemediationContext(res.todoID, c.todoItemByID(res.todoID))
	}
	if err := s.resetWaveWithRemediation(ctx, targetIdx, remediation); err != nil {
		return
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	s.launchReady(ctx)
}

// readyToLaunch reports whether every declared dependency of candidate is done
// and every task it is ordered after has settled.
func (s *dagScheduler) readyToLaunch(candidate int) bool {
	for _, dep := range s.tasks[candidate].DependsOn {
		if dep >= 0 && dep < len(s.tasks) && s.states[dep] != TaskDone {
			return false
		}
	}
	return s.orderPredecessorsSettled(candidate)
}

// orderPredecessorsSettled reports whether every task that candidate is
// ordered after has finished, with any outcome, or can no longer start in this
// batch because a declared dependency of it did not complete.
func (s *dagScheduler) orderPredecessorsSettled(candidate int) bool {
	for _, predecessor := range s.tasks[candidate].OrderAfter {
		if predecessor < 0 || predecessor >= len(s.tasks) || predecessor == candidate {
			continue
		}
		if !isTerminalTaskStatus(s.states[predecessor]) && !s.cannotStart(predecessor, make(map[int]bool)) {
			return false
		}
	}
	return true
}

// cannotStart reports whether a pending task waits on a declared dependency
// that failed, was blocked or skipped, or itself cannot start. markStranded
// blocks such a task once the batch drains.
func (s *dagScheduler) cannotStart(idx int, visited map[int]bool) bool {
	if s.states[idx] != TaskPending || visited[idx] {
		return false
	}
	visited[idx] = true
	for _, dep := range s.tasks[idx].DependsOn {
		if dep < 0 || dep >= len(s.tasks) || dep == idx || s.states[dep] == TaskDone {
			continue
		}
		if isTerminalTaskStatus(s.states[dep]) || s.cannotStart(dep, visited) {
			return true
		}
	}
	return false
}

func (s *dagScheduler) resourceConflict(candidate int) bool {
	claims := s.envelopes[candidate].ResourceScope.Claims
	for active, held := range s.activeResources {
		if active != candidate && claimsConflict(claims, held) {
			return true
		}
	}
	return false
}

func (s *dagScheduler) routeNoProgressCriterionRetry(ctx context.Context, idx int) bool {
	if idx < 0 || idx >= len(s.tasks) || s.tasks[idx].Kind == TaskKindDiagnostic || s.todoItems[idx] == nil {
		return false
	}
	item := s.coord.todoItemByID(s.todoItems[idx].ID)
	if item == nil || item.Status != TaskDone {
		return false
	}
	if item.Progress == ProgressUnknown {
		s.coord.reEvaluateAffectedCriteria(ctx, item)
	}
	failed := s.coord.failedCriteriaForTask(s.tasks[idx])
	if !criterionRetryEligible(item.Progress, failed) {
		return false
	}
	return s.routeCriterionRetry(ctx, idx, failed)
}

func criterionRetryEligible(progress TaskProgress, failed []string) bool {
	return progress == ProgressNoChange && len(failed) > 0
}

func (s *dagScheduler) routeCriterionRetry(ctx context.Context, idx int, failed []string) bool {
	if len(failed) == 0 || s.criterionRetryUsed >= s.criterionRetryBudget {
		return false
	}
	for _, targetIdx := range criterionRetryTargets(s.tasks, failed) {
		if targetIdx == idx || s.states[targetIdx] == TaskInProgress {
			continue
		}
		// A pending task has not consumed an attempt yet and may be launched
		// once as the selected remediation. A completed/errored task is a true
		// retry and must honor its own MaxRetries counter.
		if s.states[targetIdx] != TaskPending {
			// A terminal task with its own failure edge must not receive a
			// second retry policy through some other task's failed criterion.
			if s.tasks[targetIdx].OnFailure != nil {
				continue
			}
			if !CanAutomaticallyReplay(s.tasks[targetIdx]) {
				s.states[targetIdx] = TaskBlocked
				item := s.todoItems[targetIdx]
				detail := "criterion retry blocked by replay policy; reconcile before re-drive"
				s.coord.PersistFailureWithClassAndStatus(item.Agent, item.Desc, item.ID, detail, ReconcileOnly, FailurePolicy, TaskBlocked)
				s.coord.emitEvent("recovery_decision", "coordinator", s.todoItems[targetIdx].ID, map[string]interface{}{"decision": "replay_blocked", "reason": "criterion retry target is not replayable"})
				continue
			}
			maxRetries := s.tasks[targetIdx].MaxRetries
			if maxRetries <= 0 || max(s.criterionRetryCounts[targetIdx], s.retries[targetIdx], s.todoItems[targetIdx].Retries) >= maxRetries {
				continue
			}
			s.criterionRetryCounts[targetIdx]++
			s.retries[targetIdx]++
		}
		s.criterionRetryUsed++
		s.coord.report(s.coord.newEvent("criterion_retry_routed").withData(map[string]interface{}{
			"failed_criteria": failed, "from_task": s.todoItems[idx].ID,
			"target_task": s.todoItems[targetIdx].ID, "budget_used": s.criterionRetryUsed,
			"budget_limit": s.criterionRetryBudget,
		}))
		// Do not reset the target's dependent wave here. Criterion routing is a
		// remediation dispatch, not an on_failure DAG loop; resetting a whole
		// wave would bypass per-task retry counters for matching tasks.
		var remediation *RemediationContext
		if s.states[idx] == TaskError {
			remediation = buildRemediationContext(s.todoItems[idx].ID, s.coord.todoItemByID(s.todoItems[idx].ID))
		}
		if err := s.resetTaskWithRemediation(ctx, targetIdx, "criterion retry routed", remediation); err != nil {
			return false
		}
		s.coord.report(s.coord.newEvent("todos_updated").withTodos(s.coord.taskTracker.TodoList().Items()))
		s.launchReady(ctx)
		return true
	}
	return false
}

// resetWave resets the on_failure target and everything that (transitively)
// depends on it. validateOnFailureTargets guarantees the failed task itself
// is inside this set. Tasks currently in flight are only marked for reset;
// applying it immediately would let launchReady start a second concurrent
// instance (and the inflight dedup would hand that instance the stale
// in-flight result), so the reset is deferred until their event arrives.
func (s *dagScheduler) resetWave(ctx context.Context, targetIdx int) error {
	return s.resetWaveWithRemediation(ctx, targetIdx, nil)
}

func (s *dagScheduler) resetWaveWithRemediation(ctx context.Context, targetIdx int, remediation *RemediationContext) error {
	visited := make(map[int]bool)
	q := []int{targetIdx}
	for len(q) > 0 {
		curr := q[0]
		q = q[1:]
		if visited[curr] {
			continue
		}
		visited[curr] = true
		var correction *RemediationContext
		if curr == targetIdx {
			correction = remediation
		}
		if s.states[curr] == TaskInProgress {
			s.needsReset[curr] = true
			if correction != nil {
				if s.pendingRemediation == nil {
					s.pendingRemediation = make(map[int]*RemediationContext)
				}
				s.pendingRemediation[curr] = cloneRemediationContext(correction)
			}
		} else {
			if err := s.resetTaskWithRemediation(ctx, curr, "reset by DAG retry", correction); err != nil {
				return err
			}
		}
		q = append(q, s.revDeps[curr]...)
	}
	return nil
}

// resetTask returns a finished (or errored) task to Pending so it can run
// again, and invalidates its cached result so the re-run actually executes
// instead of being served the stale output. Must not be called on a task that
// is currently in flight — mark it via needsReset instead.
func (s *dagScheduler) resetTask(ctx context.Context, i int, detail string) error {
	return s.resetTaskWithRemediation(ctx, i, detail, nil)
}

func (s *dagScheduler) resetTaskWithRemediation(ctx context.Context, i int, detail string, remediation *RemediationContext) error {
	if s.draining() {
		return context.Canceled
	}
	task := s.tasks[i]
	if task.EvidenceInventoryBinding == nil {
		s.coord.invalidateTaskCacheWithTypedVerification(strings.ToLower(task.Agent), s.taskDesc(i), task.VerifySpec, task.Verify, task.VerifyMode)
	}
	if s.states[i] == TaskPending {
		if remediation != nil {
			return s.coord.CommitTaskTransition(ctx, s.todoItems[i].ID, TaskPending, TaskPending, "", "", map[string]interface{}{
				"remediation_context": remediation,
			})
		}
		return nil // never ran in this wave; nothing else to reset
	}
	if !CanAutomaticallyReplay(s.tasks[i]) {
		s.states[i] = TaskBlocked
		item := s.todoItems[i]
		detail += "; replay policy requires reconciliation"
		s.coord.PersistFailureWithClassAndStatus(item.Agent, item.Desc, item.ID, detail, ReconcileOnly, FailurePolicy, TaskBlocked)
		return nil
	}
	override := ""
	if s.tasks[i].Model != "" && s.tasks[i].Model != s.todoItems[i].Model {
		override = s.tasks[i].Model
	}
	var err error
	if override == "" {
		err = s.coord.commitTaskResetForRetry(ctx, s.todoItems[i].ID, detail, remediation)
	} else {
		err = s.coord.commitTaskResetForRetry(ctx, s.todoItems[i].ID, detail, remediation, override)
	}
	if err != nil {
		return err
	}
	if override != "" {
		s.todoItems[i].Model = override
	}
	s.restoreState(i, TaskPending)
	return nil
}

// recordResumableOutcomes records what the run left open. The scheduler states
// are the authority for that outcome: a pending occurrence was never admitted
// (a step refusal handed back by deferStepBudgetRefusal, or work the drain
// never dispatched) and a paused one was withheld from dispatch. Both keep
// their durable admission for a later run, so batch reporting and resumed-run
// accounting must not treat them as failed or as re-driven work.
func (s *dagScheduler) recordResumableOutcomes() {
	for i := range s.results {
		switch s.states[i] {
		case TaskPending, TaskPaused:
			s.results[i].resumeStatus = s.states[i]
		}
	}
}

// markStranded handles tasks whose dependencies failed and therefore never
// became ready. A dependent is blocked, not skipped: it remains unresolved and
// carries the direct producer IDs and verifier evidence that explain why no
// worker was started for it.
func (s *dagScheduler) markStranded() {
	c := s.coord
	stranded := false
	for i := range s.tasks {
		if s.states[i] != TaskPending {
			continue
		}
		item := s.todoItems[i]
		if s.draining() {
			// No worker or retry was dispatched for this occurrence. Keep its
			// durable pending state so resume can use the original admission.
			err := context.Canceled
			if c.wrapUp.Load() == wrapUpFromBudgetDrain {
				err = budgetAdmissionError{reason: c.budgetDrainReason(), wallClock: true}
			}
			s.results[i] = agentTaskResult{agentName: s.tasks[i].Agent, todoID: item.ID, task: s.taskDesc(i), err: err, idx: i}
			continue
		}
		if s.pausedWaitOnly(i, make(map[int]bool)) {
			// The occurrence never ran and is only waiting for work the
			// budget paused to resume. Keep it pending so the batch reports
			// it as resumable and a resumed run dispatches it after its
			// predecessor instead of leaving it terminal.
			s.results[i] = agentTaskResult{agentName: s.tasks[i].Agent, todoID: item.ID, task: s.taskDesc(i), idx: i}
			continue
		}
		stranded = true
		detail, class := s.strandedDependencyDetail(i)
		s.states[i] = TaskBlocked
		c.persistStrandedDependent(item, detail, class)
		s.results[i] = agentTaskResult{
			agentName: s.tasks[i].Agent,
			todoID:    item.ID,
			task:      s.taskDesc(i),
			err:       fmt.Errorf("blocked: %s", detail),
			idx:       i,
		}
	}
	if stranded {
		c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	}
}

// pausedWaitOnly reports whether a pending task waits only on budget-paused
// work, directly or through other pending tasks. Such a successor stays
// resumable instead of being persisted as a stranded dependency, while a
// terminal failed dependency anywhere in its wait chain still strands it.
func (s *dagScheduler) pausedWaitOnly(idx int, memo map[int]bool) bool {
	if idx < 0 || idx >= len(s.tasks) || s.states[idx] != TaskPending {
		return false
	}
	if waiting, ok := memo[idx]; ok {
		return waiting
	}
	memo[idx] = false
	waiting := false
	for _, dep := range s.tasks[idx].DependsOn {
		if dep < 0 || dep >= len(s.tasks) || dep == idx || s.states[dep] == TaskDone {
			continue
		}
		if s.states[dep] == TaskPending {
			if s.cannotStart(dep, make(map[int]bool)) || !s.pausedWaitOnly(dep, memo) {
				return false
			}
			waiting = true
			continue
		}
		if s.states[dep] != TaskPaused {
			return false
		}
		waiting = true
	}
	for _, pred := range s.tasks[idx].OrderAfter {
		if pred < 0 || pred >= len(s.tasks) || pred == idx || s.states[pred] == TaskDone {
			continue
		}
		if s.states[pred] == TaskPending {
			if s.cannotStart(pred, make(map[int]bool)) || !s.pausedWaitOnly(pred, memo) {
				return false
			}
			waiting = true
			continue
		}
		if s.states[pred] != TaskPaused {
			return false
		}
		waiting = true
	}
	memo[idx] = waiting
	return waiting
}

type strandedDependency struct {
	taskID string
	status TaskStatus
	verify *VerificationResult
	fail   *FailureEventPayload
}

const strandedDependencyPrefix = "blocked by failed dependency: "

func strandedDependencyHeader(taskID string, status TaskStatus) string {
	return fmt.Sprintf("producer_task_id=%s producer_status=%s", taskID, status)
}

// strandedDependencyDetail produces stable, bounded producer evidence for a
// dependent that cannot launch. The downstream failure event stores this text
// as its summary, preserving causality through checkpoints and event replay
// without fabricating a second verifier result for the dependent itself.
func (s *dagScheduler) strandedDependencyDetail(idx int) (string, TaskFailureClass) {
	if idx < 0 || idx >= len(s.tasks) {
		return "dependency did not complete successfully", FailureExecution
	}
	deps := make([]strandedDependency, 0, len(s.tasks[idx].DependsOn))
	for _, depIdx := range s.tasks[idx].DependsOn {
		if depIdx < 0 || depIdx >= len(s.tasks) || s.states[depIdx] == TaskDone {
			continue
		}
		dep := strandedDependency{status: s.states[depIdx]}
		if item := s.todoItems[depIdx]; item != nil {
			dep.taskID = item.ID
			dep.verify = item.VerifyResult
			dep.fail = item.FailureEvent
			// The scheduler records any worker error as TaskError, but the
			// canonical todo may hold a more specific outcome such as a worker
			// that reported itself blocked. Report that outcome to the
			// coordinator so it does not treat a blocked producer as retryable.
			if canonical := s.coord.todoItemByID(item.ID); canonical != nil && isTerminalTaskStatus(canonical.Status) {
				dep.status = canonical.Status
			}
		}
		if dep.taskID == "" {
			dep.taskID = fmt.Sprintf("index:%d", depIdx)
		}
		deps = append(deps, dep)
	}
	if len(deps) == 0 {
		return "dependency did not complete successfully", FailureExecution
	}
	sort.Slice(deps, func(i, j int) bool { return deps[i].taskID < deps[j].taskID })
	return formatStrandedDependencies(deps)
}

func formatStrandedDependencies(deps []strandedDependency) (string, TaskFailureClass) {
	parts := make([]string, 0, len(deps))
	class := FailureExecution
	for _, dep := range deps {
		part := strandedDependencyHeader(dep.taskID, dep.status)
		if dep.verify != nil {
			class = FailureVerify
			part += fmt.Sprintf(" verifier_command=%q verifier_exit_code=%d", utils.TruncateString(dep.verify.Command, 200), dep.verify.ExitCode)
			if text := strings.TrimSpace(dep.verify.Stderr); text != "" {
				part += fmt.Sprintf(" verifier_stderr=%q", utils.TruncateString(utils.RedactSecrets(text), 300))
			} else if text := strings.TrimSpace(dep.verify.Stdout); text != "" {
				part += fmt.Sprintf(" verifier_stdout=%q", utils.TruncateString(utils.RedactSecrets(text), 300))
			}
		} else if dep.fail != nil {
			if class == FailureExecution && dep.fail.FailureClass != "" {
				class = dep.fail.FailureClass
			}
			part += fmt.Sprintf(" producer_failure=%q", utils.TruncateString(utils.RedactSecrets(dep.fail.Summary), 300))
		}
		parts = append(parts, part)
	}
	return strandedDependencyPrefix + strings.Join(parts, "; "), class
}

// deferrableDispatchRefusal separates a dispatch refusal that the exact result
// cache may still serve from one that must stop the task before it starts. Only
// a run whose ordinary start-time budget check passes may defer: exhaustion of
// wall-clock time or of admitted tokens stops the task before capability probes
// and the cache lookup, while a refused dispatch hold on its own does not.
func (s *dagScheduler) deferrableDispatchRefusal(ctx context.Context, cacheEligible bool) (deferred, blocked error) {
	err := dispatchAdmissionErrorFor(ctx, s.coord)
	if err == nil {
		return nil, nil
	}
	admission := dispatchAdmissionFromContext(ctx)
	if cacheEligible && admission != nil && admission.refusal != nil && budgetAdmissionErrorFor(s.coord) == nil {
		return err, nil
	}
	return nil, err
}

// finishDeferredAdmission reports a cache miss under a deferred dispatch
// refusal and releases any in-flight waiters so they observe the same error.
func (s *dagScheduler) finishDeferredAdmission(cacheKey string, isOwner bool, res agentTaskResult) {
	if isOwner {
		s.inflightMu.Lock()
		if ch, ok := s.inflight[cacheKey]; ok {
			select {
			case ch <- res:
			default:
			}
			delete(s.inflight, cacheKey)
		}
		s.inflightMu.Unlock()
	}
	s.eventCh <- res
}

func (s *dagScheduler) taskDesc(i int) string {
	desc := s.tasks[i].Goal
	if s.tasks[i].Constraints != "" {
		desc += "\nconstraints: " + s.tasks[i].Constraints
	}
	return desc
}

// runTask is the per-task goroutine body. launchReady has already reserved its
// concurrency slot; handleEvent releases that slot only after serializing the
// completion into scheduler state. The task rejects duplicates, deduplicates
// against identical in-flight tasks, consults the result cache, and finally
// executes. Exactly one event is sent to eventCh on every path, including
// panics.
func (s *dagScheduler) runTask(ctx context.Context, td TaskDef, tid string, idx int, dup bool) {
	c := s.coord
	desc := td.Goal
	if td.Constraints != "" {
		desc += "\nconstraints: " + td.Constraints
	}
	agentKey := strings.ToLower(td.Agent)
	envelope := cloneTaskExecutionEnvelope(s.envelopes[idx])
	logicalToolsetDigest := envelope.LogicalToolsetDigest
	cacheKey := taskRunCacheKey(agentKey, desc, td, logicalToolsetDigest, envelope.ResourceScopeDigest, tid)
	requiresOwnEvidence := c.taskRequiresOwnEvidence(ctx, td)
	// A dispatch hold is only needed to create model output. When the ordinary
	// start-time budget check passes, the exact result cache can still serve a
	// task whose hold was refused; otherwise the refusal stops the task before
	// capability probes and the cache lookup.
	cacheEligible := !requiresOwnEvidence && td.InvariantVerification == "" && td.Action == nil && !td.Sidecar && !td.Summarize && !taskUsesVerbatimTranscript(td)
	deferredAdmissionErr, admissionBlocked := s.deferrableDispatchRefusal(ctx, cacheEligible)
	if admissionBlocked != nil {
		s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: admissionBlocked, idx: idx}
		return
	}
	var isOwner bool
	if s.budgetDrain {
		ctx = c.withAdmittedWorksetBudgetTask(ctx, tid)
	}

	if len(td.Requires) > 0 {
		reqs, missing := c.taskCapabilityRequirements(td.Requires)
		if len(missing) > 0 {
			detail := fmt.Sprintf("unknown capability requirement(s): %s", strings.Join(missing, ", "))
			c.PersistFailureWithClassAndStatus(td.Agent, desc, tid, detail, NeedsHuman, FailurePolicy, TaskBlocked)
			c.report(c.newEvent("needs_human").withAgent(td.Agent).withTodoID(tid).withMessage(detail))
			s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: capabilityBlockedError{Result: CapabilityResult{Name: strings.Join(missing, ","), Available: false, Reason: detail, CheckedAt: time.Now()}}, idx: idx}
			return
		}
		if results, err := c.checkCapabilityRequirements(ctx, reqs); err != nil {
			if blocked, ok := isCapabilityBlockedError(err); ok {
				detail := blocked.Reason
				if detail == "" {
					detail = "capability requirement blocked"
				}
				c.PersistFailureWithClassAndStatus(td.Agent, desc, tid, detail, NeedsHuman, FailurePolicy, TaskBlocked)
				c.report(c.newEvent("needs_human").withAgent(td.Agent).withTodoID(tid).withMessage(detail))
				s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: capabilityBlockedError{Result: blocked}, idx: idx}
				return
			}
			_ = results
			c.PersistFailureWithClass(td.Agent, desc, tid, c.FailureDetail(err, FailureSourceError), RetryNone, FailureExecution)
			s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: err, idx: idx}
			return
		}
	}

	defer func() {
		if r := recover(); r != nil {
			log.Printf("[PANIC] task goroutine %q/%q recovered: %v", td.Agent, tid, r)
			panicErr := fmt.Errorf("panic recovered: %v", r)
			c.PersistFailureWithClass(td.Agent, desc, tid, c.FailureDetail(panicErr, FailureSourceError), RetryNone, FailureExecution)
			res := agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: fmt.Errorf("panic recovered: %v", r), idx: idx}
			if isOwner {
				s.inflightMu.Lock()
				if ch, ok := s.inflight[cacheKey]; ok {
					select {
					case ch <- res:
					default:
					}
					delete(s.inflight, cacheKey)
				}
				s.inflightMu.Unlock()
			}
			s.eventCh <- res
		}
	}()

	if dup {
		errMsg := fmt.Errorf("duplicate task: %s - reference existing completed task instead", truncateTaskDesc(td.Goal))
		c.PersistFailureWithClass(td.Agent, desc, tid, c.FailureDetail(errMsg, FailureSourceError), RetryNone, FailureContract)
		c.report(c.newEvent("step").withAgent(td.Agent).withMessage(fmt.Sprintf("duplicate detected: %s", truncateTaskDesc(td.Goal))))
		log.Printf("[WARN] duplicate task rejected: agent=%q, task=%q", td.Agent, td.Goal)
		s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, output: "", err: errMsg, idx: idx}
		return
	}

	// In-flight dedup: the first task with a given key runs; identical
	// concurrent tasks release their slot and wait to share its result.
	if td.InvariantVerification == "" && !requiresOwnEvidence {
		s.inflightMu.Lock()
		if ch, ok := s.inflight[cacheKey]; ok {
			s.inflightMu.Unlock()
			select {
			case result := <-ch:
				s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, output: result.output, err: result.err, idx: idx}
			case <-ctx.Done():
				s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: ctx.Err(), idx: idx}
			}
			return
		}
		s.inflight[cacheKey] = make(chan agentTaskResult, 1)
		isOwner = true
		s.inflightMu.Unlock()
	}

	// Check the task result cache before running. Sidecar tasks, summarized
	// tasks, and verbatim-output tasks always run fresh: a cached prose result
	// cannot satisfy a new runner-owned transcript contract.
	if cacheEligible {
		// A deferred dispatch refusal may still settle from an exact hit, but a
		// semantic similarity probe is itself a model call the refused dispatch
		// could not afford.
		lookup, ok := c.TaskCache().Lookup(ctx, TaskCacheLookupRequest{
			Scope: TaskCacheLookupExecution, AgentKey: agentKey, Task: desc,
			VerifySpec: td.VerifySpec, Verify: td.Verify, VerifyMode: td.VerifyMode,
			LogicalToolsetDigest: logicalToolsetDigest, ResourceScopeDigest: envelope.ResourceScopeDigest,
			ExactOnly: deferredAdmissionErr != nil,
		})
		if ok {
			cached := lookup.Output
			c.report(c.newEvent("cache_hit").withAgent(td.Agent).withMessage(desc).withTodoID(tid))
			if err := c.commitTaskTransitionFromCurrent(ctx, tid, TaskDone, utils.TruncateRunes(cached, summaryMaxRunes), cached, nil); err != nil {
				s.inflightMu.Lock()
				s.inflight[cacheKey] <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: err, idx: idx}
				delete(s.inflight, cacheKey)
				s.inflightMu.Unlock()
				s.eventCh <- agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: err, idx: idx}
				return
			}
			c.recordTerminalTypedTaskResult(tid)
			c.reconcileTaskStatusProjection()
			c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
			result := agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, output: cached, idx: idx}
			s.inflightMu.Lock()
			s.inflight[cacheKey] <- result
			delete(s.inflight, cacheKey)
			s.inflightMu.Unlock()
			s.eventCh <- result
			return
		}
	}

	if deferredAdmissionErr != nil {
		s.finishDeferredAdmission(cacheKey, isOwner, agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, err: deferredAdmissionErr, idx: idx})
		return
	}
	var output string
	var err error
	if td.Sidecar {
		output, err = c.executeSidecarTask(ctx, td, tid)
	} else {
		taskCtx := withResourceClaimsReported(withTaskExecutionEnvelope(ctx, envelope))
		output, err = c.executeTask(taskCtx, td, tid)
	}
	if err == nil && !requiresOwnEvidence && td.Action == nil && td.InvariantVerification == "" {
		c.TaskCache().Store(TaskCacheStoreRequest{
			AgentKey: agentKey, Task: desc, Output: output, VerifySpec: td.VerifySpec,
			Verify: td.Verify, VerifyMode: td.VerifyMode,
			Verification:         verificationForTodo(c.taskTracker.TodoList().Items(), tid),
			LogicalToolsetDigest: logicalToolsetDigest, ResourceScopeDigest: envelope.ResourceScopeDigest,
		})
	}
	output = c.formatWorksetModelHandoff(td, output, err)
	result := agentTaskResult{agentName: td.Agent, todoID: tid, task: desc, output: output, err: err, idx: idx}
	if err == nil && td.PlanFirst && td.PlanID == "" {
		c.pendingPlansMu.Lock()
		if pe := c.pendingPlans[tid]; pe != nil && pe.Status == "submitted" {
			result.planText = pe.PlanText
		}
		c.pendingPlansMu.Unlock()
	}
	if isOwner {
		s.inflightMu.Lock()
		s.inflight[cacheKey] <- result
		delete(s.inflight, cacheKey)
		s.inflightMu.Unlock()
	}
	s.eventCh <- result
}

func taskRunCacheKey(agentKey, desc string, td TaskDef, logicalToolsetDigest, resourceScopeDigest, todoID string) string {
	key := agentKey + ":" + taskCacheIdentityWithSpec(desc, td.VerifySpec, td.Verify, td.VerifyMode)
	key += taskExecutionInputCacheIdentity(td)
	key += ":logical-tools:" + logicalToolsetDigest
	key += ":resource-scope:" + resourceScopeDigest
	// Actions can have external side effects. They must never be satisfied by
	// an output cache or coalesced with an identical in-flight request.
	if td.Action != nil {
		key += ":action:" + todoID
	}
	// A verbatim task owns a per-todo evidence artifact. Identical concurrent
	// tasks must not share an in-flight result, or the follower would report a
	// manifest for the owner's transcript instead of producing its own evidence.
	if taskUsesVerbatimTranscript(td) {
		key += ":verbatim:" + todoID
	}
	if td.WorkItem != nil {
		key += fmt.Sprintf(":work_item:%s:%s:%d:%s", td.WorkItem.WorkItemID, td.WorkItem.OwnershipMode, td.WorkItem.Revision, td.WorkItem.Digest)
		if td.WorkItem.OwnershipMode == WorkItemOwnershipReadOnly || td.WorkItem.OwnershipMode == WorkItemOwnershipJudge {
			key += ":todo:" + todoID
		}
	}
	return key
}

func taskExecutionInputCacheIdentity(task TaskDef) string {
	if task.MediaInputDigest != "" {
		return "\nmedia_input_digest:" + task.MediaInputDigest
	}
	if task.RunInputSnapshotHash == "" && task.MaterializedActionPayloadHash == "" {
		return ""
	}
	return "\nrun_input_snapshot_hash:" + task.RunInputSnapshotHash +
		"\nmaterialized_action_payload_hash:" + task.MaterializedActionPayloadHash
}

// validateOnFailureTargets checks that every on_failure index is in range and
// points at the task itself or one of its transitive depends_on ancestors.
// This guarantees the failed task is inside the reset set when the loop
// triggers; a target outside its ancestry would re-run an unrelated task
// while the failed one stays stuck.
func validateOnFailureTargets(tasks []TaskDef) error {
	for i, t := range tasks {
		if t.OnFailure == nil {
			continue
		}
		target := *t.OnFailure
		if target < 0 || target >= len(tasks) {
			return fmt.Errorf("task %d: on_failure index %d is out of range (batch has %d tasks)", i, target, len(tasks))
		}
		if target == i {
			continue
		}
		// BFS up the depends_on edges from task i looking for target.
		visited := make(map[int]bool)
		queue := append([]int(nil), tasks[i].DependsOn...)
		found := false
		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]
			if curr < 0 || curr >= len(tasks) || visited[curr] {
				continue
			}
			visited[curr] = true
			if curr == target {
				found = true
				break
			}
			queue = append(queue, tasks[curr].DependsOn...)
		}
		if !found {
			return fmt.Errorf("task %d: on_failure target %d must be the task itself or one of its (transitive) depends_on ancestors", i, target)
		}
	}
	return nil
}

// failureClassForTodo reads the terminal TaskFailureClass already persisted
// on a task's TodoItem. By the time dagScheduler.handleEvent evaluates an
// on_failure edge, this field is guaranteed set: either executeTask's own
// retry loop persisted it (via PersistFailureWithClass, using the structured
// classifier with exit-code evidence) before giving up, or the
// terminalizeTaskErrorIfUnresolved fallback classified a late/scheduler-side
// error. An empty class (no FailureEvent at all) is treated as *not*
// authorized by failureClassAllowed below — see that function's comment.
func failureClassForTodo(item *TodoItem) TaskFailureClass {
	if item == nil || item.FailureEvent == nil {
		return ""
	}
	return item.FailureEvent.FailureClass
}

// failureClassAllowed reports whether class is authorized to trigger an
// on_failure back-edge under the task's configured OnFailureClasses
// allowlist. An empty/unknown class (no captured failure evidence at all)
// is deliberately *not* authorized: this decision only ever runs once an
// operator has configured an explicit allowlist for this task (the caller
// only reaches here when len(allowlist) > 0), and for that explicit,
// deliberate configuration, treating unclassified evidence as "allowed"
// would silently reset an ancestor task on the one kind of failure Hufu
// itself could not even classify — the opposite of what an operator who
// bothered to restrict this edge would want. An unrecognized class instead
// falls through to the same self-heal/fail-closed handling as any other
// non-authorized class (see selfHealEligible).
func failureClassAllowed(class TaskFailureClass, allowed []TaskFailureClass) bool {
	for _, c := range allowed {
		if c == class {
			return true
		}
	}
	return false
}

// effectiveFailureClassForTodo is the class dagScheduler's on_failure gate
// actually evaluates an OnFailureClasses allowlist against. It is Hufu's own
// canonicalization of "what actually happened" to this task, which is not
// necessarily the same value persisted as its raw FailureEvent.FailureClass:
// a complete, honest worker self-report of failure (see
// isGenuineWorkerReportedFailure) is canonicalized to
// FailureSemanticRejection regardless of its raw class, so an operator's
// allowlist is the single, uniform authority over whether "the worker
// reported failed" may reset an ancestor — never a separate condition ORed
// alongside the class check that could silently bypass it.
func effectiveFailureClassForTodo(item *TodoItem) TaskFailureClass {
	if isRuntimeAttestedInvariantRejection(item) {
		return FailureSemanticRejection
	}
	if isGenuineWorkerReportedFailure(item) {
		return FailureSemanticRejection
	}
	return failureClassForTodo(item)
}

func isRuntimeAttestedInvariantRejection(item *TodoItem) bool {
	return item != nil && item.InvariantVerification == InvariantVerificationGate && item.TypedResult != nil &&
		isSubmittedResultSource(item.TypedResult.Source) && HasBlockingInvariantAssessment(item.InvariantVerification, item.TypedResult.InvariantVerification)
}

// isGenuineWorkerReportedFailure reports whether a task's terminal failure is
// a complete, honest self-report — the worker itself called submit_result
// with a non-success status — rather than a protocol/infrastructure abort
// that never produced a typed result at all. It is the input
// effectiveFailureClassForTodo canonicalizes into FailureSemanticRejection.
//
// This exists because Hufu's own non-terminal-status handling
// (coordinator_task_run.go's withFailureClassOverride) always reports "the
// worker submitted status: failed/partial/blocked" as TaskFailureClass =
// execution, the exact same class an app-server crash or network timeout
// gets. A fixed OnFailureClasses allowlist cannot tell these apart by the
// raw class alone: it would either let a real infra failure reset an
// ancestor (unsafe) or block a worker from ever being able to honestly
// report a confirmed defect at all (a task_result_assert-style verify-spec
// on the submitted fact fails closed for the same underlying reason — it
// rejects the submission itself rather than letting a complete, negative
// report through). A stored TypedResult with Source "submitted" (or an
// external provider's canonicalized equivalent) and Status "failed" is
// Hufu's own evidence that the worker finished its job and is reporting a
// genuine negative verdict, not that its attempt was aborted out from under
// it. "partial"/"blocked" are deliberately excluded: those mean the worker
// itself could not reach a confident verdict, which spec.md §10.1 requires
// never be treated as a semantic rejection.
func isGenuineWorkerReportedFailure(item *TodoItem) bool {
	if item == nil || item.TypedResult == nil {
		return false
	}
	return isSubmittedResultSource(item.TypedResult.Source) && item.TypedResult.Status == TaskResultStatusFailed
}

// selfHealEligible reports whether a task's terminal failure — already
// determined not to authorize an on_failure reset (see failureClassAllowed)
// — should nonetheless be retried in place, versus left in its
// already-persisted terminal state.
//
// This deliberately reuses the task's own already-persisted RetryDisposition
// (disposition.go's DecideRecovery, computed with full attempt/evidence
// context when the failure actually happened) rather than re-deriving
// eligibility from TaskFailureClass alone in a second, independently-
// maintained mapping — the two would otherwise be free to drift apart the
// next time disposition.go's per-class policy changes.
//
// RetryDisposition alone is not enough, though: RetryNone is DecideRecovery's
// disposition for at least three structurally different situations — a
// cancellation; a genuinely retryable class (execution/timeout/verification)
// that simply exhausted its own retry budget (the one this function exists
// to permit one more DAG-level attempt cycle for — never less safe than the
// legacy, no-allowlist behavior); and a resolved recovery policy that is
// explicitly RecoveryNever, which DecideRecovery also reports as RetryNone
// ("resolved recovery policy is never; no retry") *regardless of remaining
// budget*. A disposition-only check cannot tell these apart, so treating
// every RetryNone as "budget exhausted, safe to retry" would silently
// override a recovery:never (or :manual/:reconcile, or a structurally
// non-replayable side effect) task's own explicit policy — the DAG-level
// self-heal loop is itself another automatic replay, exactly what those
// policies exist to forbid. Cancellation is excluded by FailureClass
// directly (spec.md §10.1: honor a cancellation, never a remediation loop);
// the recovery-policy/replayability case is excluded by reusing
// CanAutomaticallyReplay — the same authority resetTask itself already gates
// on — rather than re-deriving that decision here a second time.
//
// Every other disposition (ReplanRequired, ReconcileOnly, NeedsHuman, or no
// FailureEvent at all) means DecideRecovery itself already decided this
// failure must not be replayed — a protocol failure classified
// ReconcileOnly, for instance, explicitly means "do not replay worker
// tools", which self-healing here would do anyway.
//
// A genuine worker self-report of failure (isGenuineWorkerReportedFailure)
// is excluded up front, before ever consulting RetryDisposition: production
// persists RetryDisposition=RetryNone for a real infra FailureExecution that
// exhausted its retry budget and for a confirmed status:failed report that
// exhausted its retry budget alike (both are class=execution to Hufu's
// generic non-terminal-status handling), so the disposition alone cannot
// tell them apart here the same way effectiveFailureClassForTodo already
// had to for the allowlist check. But it does not need to: a worker that
// gave a deliberate, honest verdict will not answer differently on a bare
// retry, so when its class was not authorized to reset the ancestor either
// (the only way this function is reached), the correct outcome is to leave
// it blocked for reconciliation, not to retry it pointlessly.
func selfHealEligible(item *TodoItem) bool {
	if isGenuineWorkerReportedFailure(item) {
		return false
	}
	if item == nil || item.FailureEvent == nil {
		return false
	}
	if item.FailureEvent.FailureClass == FailureCancelled {
		return false
	}
	if item.FailureEvent.RetryDisposition != RetryNone {
		return false
	}
	return CanAutomaticallyReplay(taskDefFromTodoItem(item))
}

// detectTaskCycle returns true if the DependsOn and OrderAfter indices form a
// cycle.
func detectTaskCycle(tasks []TaskDef) bool {
	n := len(tasks)
	state := make([]int, n) // 0=unvisited, 1=visiting, 2=done
	var dfs func(i int) bool
	dfs = func(i int) bool {
		if state[i] == 1 {
			return true
		}
		if state[i] == 2 {
			return false
		}
		state[i] = 1
		for _, dep := range slices.Concat(tasks[i].DependsOn, tasks[i].OrderAfter) {
			// Check for self-loop (task depends on itself)
			if dep == i {
				return true
			}
			if dep >= 0 && dep < n && dfs(dep) {
				return true
			}
		}
		state[i] = 2
		return false
	}
	for i := range tasks {
		if state[i] == 0 && dfs(i) {
			return true
		}
	}
	return false
}

// blockDispatch records a task that anti-thrashing stopped before dispatch.
// A replan_required block (an escalated systemic scope whose class allows
// replanning) fails the task without forcing wrap-up, so the coordinator
// receives the reason and can change approach; any other block needs a human
// and stops the run as before. The coordinator sees the reason in either case.
func (s *dagScheduler) blockDispatch(i int, disposition RetryDisposition) {
	detail := dispatchDeferredDetail
	status := TaskBlocked
	if disposition == ReplanRequired {
		detail = "systemic defect escalated for this task's scope (replan_required); dispatch a different approach or agent instead of repeating this task"
		status = TaskError
	} else {
		disposition = NeedsHuman
	}
	s.states[i] = status
	item := s.todoItems[i]
	if item == nil {
		return
	}
	s.coord.PersistFailureWithClassAndStatus(item.Agent, item.Desc, item.ID, detail, disposition, FailurePolicy, status)
	s.results[i] = agentTaskResult{idx: i, agentName: s.tasks[i].Agent, todoID: item.ID, task: s.taskDesc(i), err: fmt.Errorf("%s", detail)}
}
