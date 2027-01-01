package team

import (
	"context"
	"errors"
	"maps"
	"slices"
)

// A verifier rejection carries routing evidence but no seal or publish authority.
// On a merge conflict the writer is the first incompatible delta in stable
// merge order. Preserve the already compatible prefix.
type phaseRejection struct {
	error
	writer string
	checks *AcceptanceResult
}

func (e *phaseRejection) Unwrap() error { return e.error }

// phaseDecision is a handoff to the DAG after a drained wave. Exactly one
// of retry, stopped or published is set. Publication alone is not run success.
type phaseDecision struct {
	retry       []string
	stopped     *RunResult
	published   bool
	disposition RetryDisposition
	cause       error
}

type phasePublisher func(context.Context, *isolatedPhaseSnapshot, *phaseAcceptance) error

// phaseConvergence has one owner, the scheduler. It never starts workers.
// The scheduler retains dispatch admission, lease, cancellation and drain
// ownership. It supplies a newly frozen snapshot after each authorized retry
// and resolves dependency digests from accepted runtime evidence only.
type phaseConvergence struct {
	previous                                 *isolatedPhaseSnapshot
	targets                                  map[string]TaskFailureClass
	rounds, unchanged                        int
	contributed, passed, conflicts, resolved map[string]bool
	terminal                                 *phaseDecision
}

type phaseDependencyDigest func(taskID, workItemID string) string

// advance decides the next step for one drained wave. waveErr describes the
// wave, such as run cancellation, an exhausted run budget or a merge conflict.
// A single worker's failure, including its timeout, belongs on its task. A
// review that a merge conflict kept from starting must stay TaskPending.
func (p *phaseConvergence) advance(ctx context.Context, c *Coordinator, s *isolatedPhaseSnapshot, waveErr error, digest phaseDependencyDigest, publish phasePublisher) phaseDecision {
	if p.terminal != nil {
		return *p.terminal
	}
	if stop := phaseInterruption(ctx, c, waveErr); stop != nil {
		p.terminal = stop
		return *stop
	}
	if err := c.checkPhaseContract(s); err != nil {
		return p.block("", FailureContract, ReconcileOnly, err)
	}
	if !p.validWave(s) {
		return p.block("", FailureContract, ReconcileOnly, errContributionEvidence)
	}
	if err := c.session.WorkspaceVersion.checkPhaseRead(c.eventStore); err != nil {
		return p.block("", FailureExecution, ReconcileOnly, err)
	}
	if p.previous == nil {
		p.contributed, p.passed = map[string]bool{}, map[string]bool{}
		p.conflicts, p.resolved = map[string]bool{}, map[string]bool{}
	}
	p.previous = s
	p.rounds++
	before := p.progress()
	p.targets = make(map[string]TaskFailureClass)
	ids := slices.Sorted(maps.Keys(s.members))
	for _, id := range ids {
		if !p.inspect(ctx, c, s.members[id].item, digest) {
			if stop := phaseInterruption(ctx, c, nil); stop != nil {
				p.terminal = stop
			}
			return *p.terminal
		}
	}
	// A dependent reader can encounter a conflict before a review starts.
	// Rebuild the merge below to establish the current conflicting writer.
	mergeFailure, _ := errors.AsType[*phaseRejection](waveErr)
	if len(p.targets) == 0 {
		if waveErr != nil && (mergeFailure == nil || mergeFailure.writer == "") {
			return p.block("", ClassifyTaskFailureStructured(FailureClassificationInput{Err: waveErr}), ReconcileOnly, waveErr)
		}
		r, err := c.verifyPhaseCandidate(ctx, s)
		if stop := phaseInterruption(ctx, c, err); stop != nil {
			p.terminal = stop
			return *stop
		}
		// Combined checks can take long enough for upstream evidence to
		// change. Neither publication nor repair may use stale checks.
		for _, id := range ids {
			if current, _ := currentPhaseInputs(s.members[id].item.WorkItem, digest); !current {
				return p.block(id, FailureContract, ReplanRequired, errContributionEvidence)
			}
		}
		if err == nil {
			if stop := phaseInterruption(ctx, c, nil); stop != nil {
				p.terminal = stop
				return *stop
			}
			if err := publish(ctx, s, r); err != nil {
				// Even a lost acknowledgement can have a durable intent.
				return p.block("", FailureExecution, ReconcileOnly, err)
			}
			p.terminal = &phaseDecision{published: true}
			return *p.terminal
		}
		rejected, ok := errors.AsType[*phaseRejection](err)
		if !ok {
			return p.block("", FailureContract, ReconcileOnly, err)
		}
		p.routeRejection(s, rejected)
		if len(p.targets) == 0 {
			return p.stop(RunEvaluationInput{Acceptance: AcceptanceFailed}, ReplanRequired, err)
		}
		waveErr = err
	}
	if stop := phaseInterruption(ctx, c, nil); stop != nil {
		p.terminal = stop
		return *stop
	}
	p.unchanged++
	if p.progress() > before {
		p.unchanged = 0
	}
	return p.planRetry(c, s, ids, waveErr)
}

// Keep the group, policy and retry budgets pinned. Only selected occurrences
// may advance. Their replacement must bind the same dependency identities,
// with current digests checked again by inspect.
func (p *phaseConvergence) validWave(s *isolatedPhaseSnapshot) bool {
	old := p.previous
	if old == nil {
		return true
	}
	if s.phase != old.phase || s.runID != old.runID || s.branchID != old.branchID || s.baseline != old.baseline ||
		s.subject != old.subject || s.control != old.control || s.revision != old.revision || len(s.members) != len(old.members) {
		return false
	}
	for id, m := range old.members {
		a, b := m.item, s.members[id].item
		_, retry := p.targets[id]
		if b == nil || a.ContractID != b.ContractID || a.ContractHash != b.ContractHash || a.ContractRevision != b.ContractRevision ||
			a.Agent != b.Agent || a.SideEffect != b.SideEffect || a.MaxRetries != b.MaxRetries || a.Recovery != b.Recovery ||
			!slices.Equal(a.OnFailureClasses, b.OnFailureClasses) || !slices.Equal(a.DependsOn, b.DependsOn) || !slices.Equal(a.Advances, b.Advances) || a.Kind != b.Kind {
			return false
		}
		if !retry && (b.Retries != a.Retries || !sameCanonicalEvidence(a.WorkItem, b.WorkItem)) {
			return false
		}
		if retry && (b.Retries != a.Retries+1 || !samePhaseBinding(a.WorkItem, b.WorkItem)) {
			return false
		}
	}
	return true
}

func samePhaseBinding(a, b *WorkItemBinding) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.Dependencies) != len(b.Dependencies) {
		return false
	}
	next := a.clone()
	for i, d := range b.Dependencies {
		next.Dependencies[i].Digest = d.Digest
	}
	return workItemBindingDigest(next) == b.Digest
}

// Distinguish a known replacement (repairable) from missing evidence.
func currentPhaseInputs(b *WorkItemBinding, digest phaseDependencyDigest) (bool, error) {
	if b == nil {
		return true, nil
	}
	current := true
	for _, dep := range b.Dependencies {
		if digest == nil || dep.Digest == "" {
			return false, errContributionEvidence
		}
		actual := digest(dep.TaskID, dep.WorkItemID)
		if actual == "" {
			return false, errPhaseIncomplete
		}
		current = current && actual == dep.Digest
	}
	return current, nil
}

func (p *phaseConvergence) inspect(ctx context.Context, c *Coordinator, frozen *TodoItem, digest phaseDependencyDigest) bool {
	id := frozen.ID
	item := c.todoItemByID(id)
	if item == nil || item.Status == TaskBlocked || item.Status == TaskProtocolIncomplete {
		disposition := taskFailureDisposition(item)
		if disposition == "" {
			disposition = ReplanRequired
		}
		p.block(id, failureClassForTodo(item), disposition, errPhaseIncomplete)
		return false
	}
	if item.Retries != frozen.Retries || item.ContractHash != frozen.ContractHash || item.ContractID != frozen.ContractID ||
		item.MaxRetries != frozen.MaxRetries || item.Recovery != frozen.Recovery || item.SideEffect != frozen.SideEffect ||
		!sameCanonicalEvidence(item.WorkItem, frozen.WorkItem) {
		p.block(id, FailureContract, ReconcileOnly, errContributionEvidence)
		return false
	}
	// A reviewer waiting at the merge barrier has spent no attempt.
	if item.Status == TaskPending && p.previous.dependsOnWriter(frozen) {
		return true
	}
	if item.Status == TaskError {
		class := effectiveFailureClassForTodo(item)
		if class == FailureCancelled {
			p.stop(RunEvaluationInput{Cancelled: true}, RetryNone, context.Canceled)
			return false
		}
		if class == "" || !selfHealEligible(item) && taskFailureDisposition(item) != RetryWorker {
			p.block(id, class, taskFailureDisposition(item), errPhaseIncomplete)
			return false
		}
		p.targets[id] = class
	}
	current, err := currentPhaseInputs(frozen.WorkItem, digest)
	if err != nil {
		p.block(id, FailureExecution, ReplanRequired, err)
		return false
	}
	if !current && item.Status != TaskError {
		p.targets[id] = FailureVerify
	}
	if _, retry := p.targets[id]; retry {
		return true
	}
	if item.SideEffect == SideEffectWorkspaceWrite {
		if _, _, err := c.phaseContribution(ctx, p.previous, frozen); err != nil {
			p.block(id, FailureContract, ReconcileOnly, err)
			return false
		}
		p.contributed[id] = true
	} else if !isSuccessfulWorkerExecution(item) {
		p.block(id, FailureExecution, ReplanRequired, errPhaseIncomplete)
		return false
	}
	return true
}

// A new world ID, a repeated result or an oscillating criterion must not
// replenish the progress budget. Count each verified milestone at most once.
func (p *phaseConvergence) progress() int {
	return len(p.contributed) + len(p.passed) + len(p.resolved)
}

func (p *phaseConvergence) routeRejection(s *isolatedPhaseSnapshot, rejected *phaseRejection) {
	if rejected.writer != "" {
		p.conflicts[rejected.writer] = true
		p.targets[rejected.writer] = FailureWorkspaceConflict
		return
	}
	// Reaching combined checks proves a complete, conflict-free merge.
	maps.Copy(p.resolved, p.conflicts)
	needed, dependencies := map[string]bool{}, map[string][]string{}
	for _, criterion := range s.acceptance.Criteria {
		needed[criterion.ID], dependencies[criterion.ID] = criterion.Required, criterion.DependsOn
	}
	// Results list prerequisites first. Walk back from each required criterion
	// to the check that failed. A blocked criterion never ran, so it is no
	// evidence against the writer that advances it.
	var failed []string
	for _, result := range slices.Backward(rejected.checks.CriterionResults) {
		if !needed[result.ID] {
			continue
		}
		for _, id := range dependencies[result.ID] {
			needed[id] = true
		}
		switch result.State {
		case CriterionPassed:
			p.passed[result.ID] = true
		case CriterionFailed:
			failed = append(failed, result.ID)
		}
	}
	for id, m := range s.members {
		if len(criterionRetryTargets([]TaskDef{taskDefFromTodoItem(m.item)}, failed)) > 0 {
			p.targets[id] = FailureVerify
		}
	}
}

func (p *phaseConvergence) planRetry(c *Coordinator, s *isolatedPhaseSnapshot, ids []string, cause error) phaseDecision {
	tasks := make([]TaskDef, len(ids))
	for i, id := range ids {
		tasks[i] = taskDefFromTodoItem(s.members[id].item)
	}
	// One replan opportunity after a stagnant round, then stop. Even
	// genuinely distinct milestones cannot extend the DAG repair ceiling.
	if d, _ := decideNoProgress(NoProgressCounters{Turns: p.unchanged}, NoProgressLimits{MaxTurns: 1}, true); d == NoProgressStop || p.rounds > maxCriterionRetryBudget(tasks) {
		return p.stop(RunEvaluationInput{BudgetExceeded: true, Reason: "phase integration limit"}, ReplanRequired, cause)
	}
	failed := slices.Sorted(maps.Keys(p.targets))
	// Every dependent review observes the entire merged candidate.
	for id := range p.targets {
		if s.members[id].item.SideEffect == SideEffectWorkspaceWrite {
			for other, m := range s.members {
				if s.dependsOnWriter(m.item) && c.todoItemByID(other).Status != TaskPending {
					if _, failed := p.targets[other]; !failed {
						p.targets[other] = FailureVerify
					}
				}
			}
			break
		}
	}
	for i, id := range ids {
		class, retry := p.targets[id]
		if !retry {
			continue
		}
		item, task := s.members[id].item, tasks[i]
		// A workflow repair allowance cannot replenish a member's retries.
		limit := min(task.MaxRetries, c.phaseWorkflow.repairRetryLimit(task.MaxRetries))
		disposition, _ := DecideRecovery(RecoveryDecisionInput{
			FailureClass: class, SideEffect: task.SideEffect, RecoveryPolicy: ResolveRecoveryPolicy(task.Recovery, task.SideEffect, c.unattended, c.ExecutionProfile()),
			Attempt: item.Retries + 1, MaxRetries: limit + 1, Replayable: CanAutomaticallyReplay(task), EvidenceComplete: true,
		})
		if disposition != RetryWorker {
			return p.block(id, class, disposition, cause)
		}
	}
	// Only the original failures spend signature budget. Invalidated
	// reviews are downstream effects. Keep diagnostics out of the key.
	for _, id := range failed {
		task := taskDefFromTodoItem(s.members[id].item)
		if task.ID == "" {
			task.ID = id
		}
		class := p.targets[id]
		if !c.phaseWorkflow.permitRepairRetry(task, errors.New(string(class))) {
			return p.block(id, class, ReplanRequired, cause)
		}
	}
	return phaseDecision{retry: slices.Sorted(maps.Keys(p.targets)), disposition: RetryWorker, cause: cause}
}

func phaseInterruption(ctx context.Context, c *Coordinator, err error) *phaseDecision {
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if err == nil {
		err = budgetAdmissionErrorFor(c)
	}
	if err == nil {
		return nil
	}
	var input RunEvaluationInput
	var refusal budgetAdmissionError
	switch {
	case errors.Is(context.Cause(ctx), ErrInvocationStalled):
		input.Stalled = true
	case errors.Is(err, context.Canceled):
		input.Cancelled = true
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &refusal), isAttemptBudgetExceeded(err):
		input.BudgetExceeded = true
	case ClassifyProviderError(err) == ProviderRateLimited:
		// The provider quota controller already owns backoff and resends.
		input.UnresolvedTasks = []TaskReference{{Status: string(TaskBlocked), FailureClass: FailureExecution}}
	default:
		return nil
	}
	result := EvaluateRunOutcome(input)
	return &phaseDecision{stopped: &result, disposition: RetryNone, cause: err}
}

func (p *phaseConvergence) block(id string, class TaskFailureClass, disposition RetryDisposition, cause error) phaseDecision {
	task := TaskReference{ID: id, Status: string(TaskBlocked), FailureClass: class, RetryDisposition: disposition, NextAction: RecoveryNextAction(disposition)}
	return p.stop(RunEvaluationInput{UnresolvedTasks: []TaskReference{task}}, disposition, cause)
}

func (p *phaseConvergence) stop(input RunEvaluationInput, disposition RetryDisposition, cause error) phaseDecision {
	result := EvaluateRunOutcome(input)
	p.terminal = &phaseDecision{stopped: &result, disposition: disposition, cause: cause}
	return *p.terminal
}
