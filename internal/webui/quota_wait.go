package webui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

func (q *jobQueue) classifyFinishedInvocation(ctx context.Context, job storedJob, observed InvocationStatus) storedJob {
	applyInvocation(&job, observed)
	job.State = finished
	now := q.clock.Now()
	if observed.Outcome != "partial" || observed.StopReason != "budget_exceeded" || !observed.QuotaCooldownUntil.After(now) {
		return job
	}
	wait := observed.QuotaCooldownUntil.Sub(now)
	target := resumeTarget(job)
	remaining := q.limits.MaxTotalQuotaWait - time.Duration(job.totalWaitMS)*time.Millisecond
	if job.WaitCount >= q.limits.MaxQuotaWaitsPerJob || wait > remaining {
		job.Progress = utils.RedactSecrets(fmt.Sprintf(
			"quota wait budget exhausted; hufu resume %s %s %s",
			shellQuote("--team="+target.Team), shellQuote("--branch="+target.BranchID), shellQuote("--run="+target.RunID)))
		return job
	}
	if err := q.executor.PreflightResume(ctx, target); err != nil {
		return quotaPreflightFailure(job, err)
	}
	job.State = waiting
	job.Progress = ""
	job.NotBefore = observed.QuotaCooldownUntil.UTC()
	job.WaitCount++
	job.totalWaitMS += wait.Milliseconds()
	return job
}

func shellQuote(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

func resumeTarget(job storedJob) ResumeTarget {
	return ResumeTarget{Team: job.Team, BranchID: job.BranchID, RunID: job.RunID}
}

func quotaPreflightFailure(job storedJob, err error) storedJob {
	job.State = failed
	job.Progress = utils.RedactSecrets(fmt.Sprintf("quota resume preflight: %v", err))
	job.NotBefore = time.Time{}
	return job
}

// wakeWaiting runs after the head's deadline and an initial lease probe.
// Preflight is read-only. A second probe narrows the interval between the
// workspace check and the transaction authorizing the resume.
func (q *jobQueue) wakeWaiting(job storedJob, retry *leaseRetry) (time.Duration, error) {
	if err := q.executor.PreflightResume(q.ctx, resumeTarget(job)); err != nil {
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.ctx.Err() != nil {
			return -1, nil
		}
		_, err = q.store.transition(q.ctx, quotaPreflightFailure(job, err), waiting)
		return 0, err
	}
	if progress := q.headLeaseStatus(job.Team); progress != "" {
		return q.deferForLease(job, retry, progress)
	}
	if delay := job.NotBefore.Sub(q.clock.Now()); delay > 0 {
		return delay, nil
	}
	return 0, q.launch(job)
}
