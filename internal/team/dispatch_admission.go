package team

import "context"

// Dispatch admission reserves a model worker's share of the run token budget
// before the DAG scheduler starts it, so concurrently launched workers cannot
// all observe the same remaining budget. Tasks whose known execution path
// creates no model output take no such hold: native actions run a provider,
// and structured steps run by the default declared-tool runner execute exact
// tools. Their existing start-time budget check still applies, and any model
// call they make reserves at its own step. The layers are checked as one unit:
//
//   - team: the max-concurrent slot, acquired by launchReady before this runs;
//   - worker: the estimate is clamped to the worker's per-attempt content cap;
//   - run: the token ledger reservation, made atomically under its mutex.
//
// A refusal at any layer leaves the ledger untouched and the caller releases
// the team slot, so no layer keeps a partial charge. The hold is an estimate
// (task prompt plus the worker's configured output cap); exact settlement from
// provider usage stays with the per-step reservations that follow. A step takes
// over the hold instead of stacking on it and is admitted against usage and
// other in-flight steps only, never against a sibling's provisional hold: the
// sibling may settle without a model call, and waiting would happen while this
// worker holds the backend slot the sibling needs to reach its own first step.
type dispatchAdmissionKey struct{}

type dispatchPriority int

const (
	dispatchPriorityNormal dispatchPriority = iota
	dispatchPriorityLow
	dispatchPriorityReview
)

// dispatchPriorityForTask classifies a task for wrap-up reserve enforcement
// and low-priority pausing during budget degradation.
func dispatchPriorityForTask(td TaskDef) dispatchPriority {
	if !td.Optional && (td.Phase == PhaseVerify || td.InvariantVerification == InvariantVerificationGate) {
		return dispatchPriorityReview
	}
	if td.Optional || td.Kind == TaskKindDiagnostic || td.Sidecar {
		return dispatchPriorityLow
	}
	return dispatchPriorityNormal
}

// dispatchAdmission is one worker dispatch's reservation. hold is guarded by
// the run ledger's mutex; refusal is set before the task goroutine starts and
// never changes afterwards.
type dispatchAdmission struct {
	hold     tokenStepReservation
	refusal  error
	priority dispatchPriority
}

func withDispatchAdmission(ctx context.Context, admission *dispatchAdmission) context.Context {
	if admission == nil {
		return ctx
	}
	return context.WithValue(ctx, dispatchAdmissionKey{}, admission)
}

func dispatchAdmissionFromContext(ctx context.Context) *dispatchAdmission {
	admission, _ := ctx.Value(dispatchAdmissionKey{}).(*dispatchAdmission)
	return admission
}

// dispatchTokenEstimate is the conservative size of one worker dispatch: the
// task text plus the output the worker is configured to generate, never more
// than the worker's per-attempt content cap.
func (c *Coordinator) dispatchTokenEstimate(td TaskDef, desc string) int64 {
	estimate := int64((len(desc) + 3) / 4)
	estimate += int64(c.resolveAgentMaxOutputTokens(c.agentDefByName(td.Agent)))
	if estimate < 1 {
		estimate = 1
	}
	if limit := int64(c.reliabilityConfig().MaxTokensPerAttempt); limit > 0 && estimate > limit {
		estimate = limit
	}
	return estimate
}

// dispatchUsesModelOutput reports whether the task's known execution path
// creates model output. The scheduler must classify before starting the task,
// so this mirrors executeTask's deterministic branches rather than discovering
// the path after a hold was taken.
func (c *Coordinator) dispatchUsesModelOutput(td TaskDef) bool {
	if td.Action != nil {
		return false
	}
	if len(td.Execution.Steps) == 0 {
		return true
	}
	_, exactToolRunner := c.configuredStructuredStepRunner().(*coordinatorDeclaredToolRunner)
	return !exactToolRunner
}

// admitDispatch admits one model worker dispatch against the run token budget.
// Tasks that create no model output return nil: they take no hold, and their
// start-time budget check remains the ordinary one. Otherwise the returned
// admission is never nil; a non-nil refusal means the run budget cannot absorb
// the dispatch and nothing was reserved. With no token limit configured the
// call is a no-op.
func (c *Coordinator) admitDispatch(td TaskDef, desc string) *dispatchAdmission {
	if !c.dispatchUsesModelOutput(td) {
		return nil
	}
	priority := dispatchPriorityForTask(td)
	admission := &dispatchAdmission{priority: priority}
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return admission
	}
	reservation, err := owner.reserveDispatchForPriority(c.dispatchTokenEstimate(td, desc), priority)
	if err != nil {
		if budgetErr, ok := err.(budgetAdmissionError); ok {
			admission.refusal = budgetErr
		} else {
			admission.refusal = budgetAdmissionError{reason: err.Error()}
		}
		return admission
	}
	admission.hold = reservation
	return admission
}

// releaseDispatch returns an unused hold to the ledger. It never changes
// tokens already charged and is safe to call after the hold was handed off.
func (c *Coordinator) releaseDispatch(admission *dispatchAdmission) {
	if admission == nil {
		return
	}
	c.releaseTokenStep(&admission.hold)
}

// reserveTokenStepFor reserves one model step. The first step of a dispatched
// worker takes over that worker's dispatch hold instead of stacking on top of
// it; later steps, and callers outside the DAG scheduler, reserve normally.
func (c *Coordinator) reserveTokenStepFor(ctx context.Context, amount int64) (tokenStepReservation, error) {
	admission := dispatchAdmissionFromContext(ctx)
	owner := c.tokenBudgetRoot()
	if admission == nil || owner == nil || amount <= 0 {
		return c.reserveTokenStep(amount)
	}
	return owner.reserveStepHandoff(&admission.hold, amount, admission.priority)
}

// dispatchAdmissionErrorFor reports why a task that already owns its team slot
// must not run: the refusal recorded at dispatch, else an exhausted wall-clock
// budget. Token exhaustion observed here may come from a sibling's step
// reservation filling the ledger after this task's own dispatch was admitted;
// this task's held share is still valid, and its first step admission decides
// how much of the ledger it can use. A task that creates no model output has
// no dispatch hold, so it keeps the ordinary start-time check, which counts
// usage and in-flight steps rather than sibling holds.
func dispatchAdmissionErrorFor(ctx context.Context, c *Coordinator) error {
	admission := dispatchAdmissionFromContext(ctx)
	if admission != nil && admission.refusal != nil {
		return admission.refusal
	}
	err := budgetAdmissionErrorFor(c)
	if admission != nil {
		if budget, ok := err.(budgetAdmissionError); ok && !budget.wallClock {
			return nil
		}
	}
	return err
}
