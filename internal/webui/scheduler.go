package webui

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

type activeJob struct {
	seq        int64
	cancel     context.CancelFunc
	completion chan jobCompletion

	progress, initial, invocation string
}

type jobCompletion struct {
	result RunResult
	err    error
}

func (a *activeJob) apply(job *storedJob) {
	job.Progress = cmp.Or(a.progress, job.Progress)
	job.InitialInvocationID = cmp.Or(job.InitialInvocationID, a.initial)
	job.InvocationID = cmp.Or(a.invocation, job.InvocationID)
}

func (q *jobQueue) schedule() {
	defer close(q.done)
	q.err = errors.Join(q.scheduleJobs(), q.store.db.Close())
}

type leaseRetry struct {
	seq      int64
	deadline time.Time
}

func (q *jobQueue) scheduleJobs() error {
	var retry leaseRetry
	for q.ctx.Err() == nil {
		delay, err := q.tryStartHead(&retry)
		if err != nil {
			if errors.Is(err, context.Canceled) && q.ctx.Err() != nil {
				return nil
			}
			return err
		}
		if active := q.active; active != nil {
			completed := <-active.completion
			active.cancel()
			if err := q.settle(active, completed); err != nil {
				return err
			}
			continue
		}
		q.awaitChange(delay)
	}
	return nil
}

func (q *jobQueue) awaitChange(delay time.Duration) {
	var tick <-chan time.Time
	if delay >= 0 {
		timer := q.clock.NewTimer(delay)
		defer timer.Stop()
		tick = timer.C()
	}
	select {
	case <-q.ctx.Done():
	case <-q.wake:
	case <-tick:
	}
}

func (q *jobQueue) tryStartHead(retry *leaseRetry) (time.Duration, error) {
	if err := q.checkUnpaused(q.ctx, q.store.db); err != nil {
		if errors.Is(err, errQueuePaused) {
			return -1, nil
		}
		return 0, err
	}
	job, err := scanJob(q.store.db.QueryRowContext(q.ctx, jobSelect+" AND state IN "+activeJobStates+
		" ORDER BY seq LIMIT 1", q.store.projectHash))
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	if err != nil {
		return 0, err
	}
	if job.State != queued && job.State != waiting {
		return -1, nil
	}
	if delay := job.NotBefore.Sub(q.clock.Now()); job.State == waiting && delay > 0 {
		return delay, nil
	}
	if retry.seq == job.seq {
		if delay := retry.deadline.Sub(q.clock.Now()); delay > 0 {
			return delay, nil
		}
	}
	if progress := q.headLeaseStatus(job.Team); progress != "" {
		return q.deferForLease(job, retry, progress)
	}
	if job.State == waiting {
		return q.wakeWaiting(job, retry)
	}
	return 0, q.launch(job)
}

func (q *jobQueue) headLeaseStatus(team string) string {
	status, err := q.executor.InspectInvocation(q.ctx, team, "")
	if err != nil {
		return fmt.Sprintf("inspect team workspace lock: %v", err)
	}
	if status.State != InvocationNotFound {
		return "waiting for team workspace lock"
	}
	return ""
}

func (q *jobQueue) deferForLease(job storedJob, retry *leaseRetry, progress string) (time.Duration, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return -1, nil
	}
	progress = utils.RedactSecrets(progress)
	if job.Progress != progress {
		job.Progress = progress
		if _, err := q.store.transition(q.ctx, job, job.State); err != nil {
			return 0, err
		}
	}
	*retry = leaseRetry{seq: job.seq, deadline: q.clock.Now().Add(q.limits.LeaseRetryInterval)}
	return q.limits.LeaseRetryInterval, nil
}

func (q *jobQueue) launch(job storedJob) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return nil
	}
	previous := job.State
	target := resumeTarget(job)
	if previous == waiting {
		if job.NotBefore.After(q.clock.Now()) {
			return nil
		}
		// A crash before the next invocation is identified must never
		// reconcile against the prior run as if it were the new attempt.
		job.InvocationID, job.NotBefore = "", time.Time{}
		job.RunID, job.BranchID = "", ""
		job.Outcome, job.Result = "", ""
	}
	job.State, job.Progress = running, ""
	if job.StartedAt.IsZero() {
		job.StartedAt = q.clock.Now().UTC()
	}
	applied, err := q.store.transition(q.ctx, job, previous)
	if err != nil || !applied {
		return err
	}
	ctx, cancel := context.WithCancel(q.ctx)
	active := &activeJob{seq: job.seq, cancel: cancel, completion: make(chan jobCompletion, 1)}
	q.active = active
	go func() {
		update := func(update Update) { q.update(active, update) }
		var result RunResult
		var err error
		if previous == waiting {
			result, err = q.executor.RunResume(ctx, target, update)
		} else {
			result, err = q.executor.RunInitial(ctx, job.Job, update)
		}
		active.completion <- jobCompletion{result: result, err: err}
	}()
	return nil
}

func (q *jobQueue) update(active *activeJob, update Update) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active != active {
		return
	}
	if update.Progress != "" {
		active.progress = utils.RedactSecrets(update.Progress)
	}
	if update.InvocationID == "" || update.InvocationID == active.invocation {
		return
	}
	active.invocation = update.InvocationID
	active.initial = cmp.Or(active.initial, update.InvocationID)
	if err := q.store.recordInvocation(context.WithoutCancel(q.ctx), active.seq, active.invocation); err != nil {
		active.progress = utils.RedactSecrets(err.Error())
	}
}

func (q *jobQueue) settle(active *activeJob, completed jobCompletion) error {
	ctx := context.WithoutCancel(q.ctx)
	q.mu.Lock()
	job, err := scanJob(q.store.db.QueryRowContext(ctx, jobSelect+" AND seq = ?", q.store.projectHash, active.seq))
	active.apply(&job)
	q.mu.Unlock()
	if err != nil {
		return fmt.Errorf("load completed Web job: %w", err)
	}
	job.InvocationID = cmp.Or(completed.result.InvocationID, job.InvocationID)
	job.InitialInvocationID = cmp.Or(job.InitialInvocationID, job.InvocationID)
	observed, inspectErr := q.executor.InspectInvocation(ctx, job.Team, job.InvocationID)
	var classified storedJob
	known := inspectErr == nil && observed.State == InvocationFinished && job.InvocationID != ""
	if known {
		state, err := q.store.state(ctx, active.seq)
		if err != nil {
			return err
		}
		if state != cancelling {
			classified = q.classifyFinishedInvocation(ctx, job, observed)
		}
	}

	// A cancellation can be committed while the event store is being read.
	// Read the durable state again before choosing the terminal transition.
	q.mu.Lock()
	defer q.mu.Unlock()
	state, err := q.store.state(ctx, active.seq)
	if err != nil {
		return err
	}
	job.State = state
	switch {
	case classified.State != "" && state != cancelling:
		job = classified
	case known:
		job = settleCancelledInvocation(job, observed)
	default:
		q.classifyExit(&job, observed, inspectErr, completed)
	}
	applied, err := q.store.transition(ctx, job, state)
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("web job changed during completion")
	}
	q.active = nil
	return nil
}

func (q *jobQueue) classifyExit(job *storedJob, observed InvocationStatus, inspectErr error, completed jobCompletion) {
	switch {
	case observed.State == InvocationLeaseBusy || (job.State == cancelling && inspectErr != nil):
		markInterrupted(job, inspectErr, false)
	case q.ctx.Err() != nil:
		markInterrupted(job, inspectErr, inspectErr == nil &&
			(observed.State == InvocationNotFound || observed.State == InvocationUnfinished))
	case job.State == cancelling:
		job.State = cancelled
	case completed.result.Outcome != "":
		job.State, job.Outcome, job.Result = finished, completed.result.Outcome, redactedJobResult(completed.result.Result)
	default:
		job.State = failed
		err := cmp.Or(completed.err, inspectErr)
		if err == nil {
			err = errors.New("hufu exited without a recorded outcome")
		}
		job.Progress = utils.RedactSecrets(err.Error())
	}
}

func applyInvocation(job *storedJob, observed InvocationStatus) {
	job.RunID, job.BranchID = observed.RunID, observed.BranchID
	job.Outcome, job.Result = observed.Outcome, redactedJobResult(observed.Result)
}

func settleCancelledInvocation(job storedJob, observed InvocationStatus) storedJob {
	applyInvocation(&job, observed)
	job.State = finished
	if observed.Outcome == "cancelled" {
		job.State = cancelled
	}
	return job
}

func markInterrupted(job *storedJob, err error, acknowledged bool) {
	job.State, job.Acknowledged = interrupted, acknowledged
	job.Progress = "Web task was interrupted before its final outcome could be confirmed."
	if err != nil {
		job.Progress = utils.RedactSecrets(err.Error())
	}
}

func (q *jobQueue) reconcile(ctx context.Context, legacyPath string, acknowledge bool) error {
	var other bool
	if err := q.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM web_jobs WHERE project_hash <> ?
		AND (state IN ('running','cancelling') OR (state = 'interrupted' AND acknowledged = 0)))`,
		q.store.projectHash).Scan(&other); err != nil {
		return fmt.Errorf("check other projects for Web job interruptions: %w", err)
	}
	if other {
		return errors.New("another project has a Web task that requires reconciliation; start hufu serve from that project")
	}
	if err := checkOtherLegacyProjects(legacyPath); err != nil {
		return err
	}
	legacy, err := readLegacyJobs(legacyPath)
	if err != nil {
		return err
	}
	q.legacy = legacy
	jobs, err := q.store.selectJobs(ctx, " AND state IN ('running','cancelling') ORDER BY seq")
	if err != nil {
		return err
	}
	for _, job := range jobs {
		state := job.State
		status, inspectErr := q.executor.InspectInvocation(ctx, job.Team, job.InvocationID)
		switch {
		case status.State == InvocationLeaseBusy:
			return errors.New("a previous Web task still holds its workspace lock; stop the leftover Hufu process before restarting serve")
		case inspectErr == nil && status.State == InvocationFinished && job.InvocationID != "":
			if state == cancelling {
				job = settleCancelledInvocation(job, status)
			} else {
				job = q.classifyFinishedInvocation(ctx, job, status)
			}
		default:
			markInterrupted(&job, inspectErr, false)
		}
		if _, err := q.store.transition(ctx, job, state); err != nil {
			return err
		}
	}
	if !acknowledge {
		return nil
	}
	jobs, err = q.store.selectJobs(ctx, " AND state = 'interrupted' AND acknowledged = 0 ORDER BY seq")
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if err := verifyInterruptedLease(ctx, q.executor, job.Job); err != nil {
			return err
		}
		job.Acknowledged = true
		if _, err := q.store.transition(ctx, job, interrupted); err != nil {
			return err
		}
	}
	if legacyInterrupted(q.legacy) {
		return acknowledgeLegacyJob(ctx, q.executor, legacyPath, q.legacy)
	}
	return nil
}

func verifyInterruptedLease(ctx context.Context, executor Executor, job Job) error {
	status, err := executor.InspectInvocation(ctx, job.Team, "")
	if err != nil {
		return fmt.Errorf("inspect Web workspace before acknowledging interruption: %w", err)
	}
	if status.State != InvocationNotFound {
		return errors.New("cannot acknowledge interrupted Web task while its workspace lock may still be held")
	}
	return nil
}
