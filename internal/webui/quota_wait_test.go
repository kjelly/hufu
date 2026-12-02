package webui

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	originalInvocation = "initial-invocation"
	resumedInvocation  = "resumed-invocation"
)

func TestQuotaWaitPersistsAndResumesAheadOfQueuedJob(t *testing.T) {
	opts := testOptions(t)
	clock := newTestClock()
	opts.Clock = clock
	until := clock.Now().Add(2 * time.Hour)
	initials := make(chan string, 4)
	preflights := make(chan ResumeTarget, 4)
	resumes := make(chan ResumeTarget, 4)
	resumeReported := make(chan struct{})
	resumeExit := make(chan struct{})
	opts.Commands.Executor = testExecutor{
		initial: func(_ context.Context, job Job, update func(Update)) (RunResult, error) {
			initials <- job.ID
			if job.ID != firstJob {
				return RunResult{Outcome: "completed"}, nil
			}
			update(Update{InvocationID: originalInvocation})
			return RunResult{InvocationID: originalInvocation, Outcome: "partial", StopReason: "budget_exceeded"}, nil
		},
		inspect: quotaInspector(until),
		preflight: func(_ context.Context, target ResumeTarget) error {
			preflights <- target
			return nil
		},
		resume: func(ctx context.Context, target ResumeTarget, update func(Update)) (RunResult, error) {
			resumes <- target
			update(Update{InvocationID: resumedInvocation})
			close(resumeReported)
			select {
			case <-resumeExit:
				return RunResult{InvocationID: resumedInvocation, Outcome: "partial"}, nil
			case <-ctx.Done():
				return RunResult{}, ctx.Err()
			}
		},
	}
	target := ResumeTarget{Team: "alpha", BranchID: "branch", RunID: "initial-run"}
	server, stop := startTestServer(t, opts)
	requireStatus(t, submitJob(t, server, firstJob, "review A"), http.StatusAccepted)
	if id := awaitValue(t, initials); id != firstJob {
		t.Fatalf("initial job = %s", id)
	}
	if got := awaitValue(t, preflights); got != target {
		t.Fatalf("initial preflight target = %+v", got)
	}
	job := awaitJob(t, server, firstJob, waiting)
	initialStart := job.StartedAt
	if job.WaitCount != 1 || !job.NotBefore.Equal(until) || job.Outcome != "partial" ||
		job.RunID != target.RunID || job.BranchID != target.BranchID || job.InitialInvocationID != originalInvocation {
		t.Fatalf("persisted quota waiting job = %+v", job)
	}
	requireStatus(t, submitJob(t, server, secondJob, "review B"), http.StatusAccepted)
	awaitJob(t, server, secondJob, queued)
	stop()

	// Use a separate clock to make timers from the prior server irrelevant.
	clock = newTestClock()
	clock.advance(time.Hour)
	opts.Clock = clock
	server, _ = startTestServer(t, opts)
	timer := awaitValue(t, clock.created)
	if timer.deadline != until {
		t.Fatalf("restart timer due at %v, expected %v", timer.deadline, until)
	}
	awaitJob(t, server, firstJob, waiting)
	awaitJob(t, server, secondJob, queued)
	if len(initials)+len(resumes)+len(preflights) != 0 {
		t.Fatal("restart before deadline executed or preflighted a child")
	}
	clock.advance(time.Hour)
	if got := awaitValue(t, preflights); got != target {
		t.Fatalf("wake preflight target = %+v", got)
	}
	if got := awaitValue(t, resumes); got != target {
		t.Fatalf("resume target = %+v", got)
	}
	awaitValue(t, resumeReported)
	job = awaitJob(t, server, firstJob, running)
	if job.InitialInvocationID != originalInvocation || job.InvocationID != resumedInvocation ||
		!job.StartedAt.Equal(initialStart) || !job.NotBefore.IsZero() || len(initials) != 0 {
		t.Fatalf("resume replaced the initial identity, retained old timing, or ran another job: %+v", job)
	}
	close(resumeExit)
	job = awaitJob(t, server, firstJob, finished)
	if job.Outcome != "completed" || job.RunID != "resumed-run" || job.Result != "canonical resume" ||
		job.InvocationID != resumedInvocation || len(resumes)+len(preflights) != 0 {
		t.Fatalf("incorrect resume completion: %+v", job)
	}
	if id := awaitValue(t, initials); id != secondJob {
		t.Fatalf("next initial job = %s", id)
	}
	awaitJob(t, server, secondJob, finished)
}

func TestQuotaResumeRejectsPreflightErrorsAndNonCandidates(t *testing.T) {
	for _, tc := range []struct {
		name           string
		rejectCall     int
		stopReason     string
		offset         time.Duration
		inspectError   bool
		limit          time.Duration
		wantState      jobState
		wantPreflights int32
		wantProgress   string
	}{
		{name: "entry preflight rejected", rejectCall: 1, wantState: failed, wantPreflights: 1, wantProgress: "quota resume preflight"},
		{name: "wake preflight rejected", rejectCall: 2, wantState: failed, wantPreflights: 2, wantProgress: "quota resume preflight"},
		{name: "non budget partial", stopReason: "acceptance_failed", wantState: finished},
		{name: "expired cooldown", offset: -time.Minute, wantState: finished},
		{name: "inspect error falls back to stdout", inspectError: true, wantState: finished},
		{name: "duration budget exhausted", limit: time.Hour, wantState: finished, wantProgress: "quota wait budget exhausted; hufu resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			clock := newTestClock()
			opts.Clock = clock
			opts.Limits.MaxTotalQuotaWait = tc.limit
			until := clock.Now().Add(2 * time.Hour)
			if tc.offset != 0 {
				until = clock.Now().Add(tc.offset)
			}
			var preflights, resumes atomic.Int32
			opts.Commands.Executor = testExecutor{
				initial: func(context.Context, Job, func(Update)) (RunResult, error) {
					return RunResult{InvocationID: originalInvocation, Outcome: "partial", StopReason: "budget_exceeded"}, nil
				},
				inspect: func(ctx context.Context, team, id string) (InvocationStatus, error) {
					status, err := quotaInspector(until)(ctx, team, id)
					if id == "" {
						return status, err
					}
					if tc.inspectError {
						return status, errors.New("unsupported runtime schema")
					}
					if tc.stopReason != "" {
						status.StopReason = tc.stopReason
					}
					return status, nil
				},
				preflight: func(context.Context, ResumeTarget) error {
					if int(preflights.Add(1)) == tc.rejectCall {
						return errors.New("launch policy changed\nAuthorization: Bearer secret-token")
					}
					return nil
				},
				resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
					resumes.Add(1)
					return RunResult{}, errors.New("unexpected resume")
				},
			}
			server, _ := startTestServer(t, opts)
			requireStatus(t, submitJob(t, server, firstJob, "review A"), http.StatusAccepted)
			if tc.rejectCall == 2 {
				awaitJob(t, server, firstJob, waiting)
				awaitValue(t, clock.created)
				clock.advance(2 * time.Hour)
			}
			job := awaitJob(t, server, firstJob, tc.wantState)
			if job.Outcome != "partial" || preflights.Load() != tc.wantPreflights || resumes.Load() != 0 ||
				!strings.Contains(job.Progress, tc.wantProgress) || strings.Contains(job.Progress, "secret-token") {
				t.Fatalf("job=%+v, preflights=%d, resumes=%d", job, preflights.Load(), resumes.Load())
			}
		})
	}
}

func TestQuotaWaitBudgetIncludesPreviousAttemptsAndTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts int
		duration time.Duration
	}{
		{name: "attempts", attempts: 1},
		{name: "total duration", duration: 90 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			clock := newTestClock()
			opts.Clock = clock
			opts.Limits.MaxQuotaWaitsPerJob = tc.attempts
			opts.Limits.MaxTotalQuotaWait = tc.duration
			var preflights, resumes atomic.Int32
			opts.Commands.Executor = testExecutor{
				initial: func(context.Context, Job, func(Update)) (RunResult, error) {
					return RunResult{InvocationID: originalInvocation}, nil
				},
				inspect: func(ctx context.Context, team, id string) (InvocationStatus, error) {
					status, err := quotaInspector(clock.Now().Add(time.Hour))(ctx, team, id)
					if id == resumedInvocation {
						status.Outcome, status.StopReason = "partial", "budget_exceeded"
						status.QuotaCooldownUntil = clock.Now().Add(time.Hour)
					}
					return status, err
				},
				preflight: func(context.Context, ResumeTarget) error { preflights.Add(1); return nil },
				resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
					resumes.Add(1)
					return RunResult{InvocationID: resumedInvocation}, nil
				},
			}
			server, _ := startTestServer(t, opts)
			requireStatus(t, submitJob(t, server, firstJob, "review A"), http.StatusAccepted)
			awaitJob(t, server, firstJob, waiting)
			awaitValue(t, clock.created)
			clock.advance(time.Hour)
			job := awaitJob(t, server, firstJob, finished)
			if job.WaitCount != 1 || job.Outcome != "partial" || job.InitialInvocationID != originalInvocation ||
				job.InvocationID != resumedInvocation || job.RunID != "resumed-run" ||
				!strings.Contains(job.Progress, "quota wait budget exhausted") || preflights.Load() != 2 || resumes.Load() != 1 {
				t.Fatalf("job after wait exhaustion=%+v, checks=%d, resumes=%d", job, preflights.Load(), resumes.Load())
			}
		})
	}
}

func TestWaitingQuotaJobRechecksClockAndLease(t *testing.T) {
	opts := testOptions(t)
	clock := newTestClock()
	opts.Clock = clock
	opts.Limits.LeaseRetryInterval = time.Minute
	until := clock.Now().Add(time.Hour)
	seedWebJobs(t, opts, Job{
		ID: firstJob, State: waiting, NotBefore: until, InvocationID: originalInvocation,
		InitialInvocationID: originalInvocation, RunID: "initial-run", BranchID: "branch",
	})
	var locked atomic.Bool
	locked.Store(true)
	var preflights, resumes atomic.Int32
	results := make(chan time.Time, 2)
	opts.Commands.Executor = testExecutor{
		inspect: func(ctx context.Context, team, id string) (InvocationStatus, error) {
			if id == "" && locked.Load() {
				return InvocationStatus{State: InvocationLeaseBusy}, nil
			}
			return quotaInspector(until)(ctx, team, id)
		},
		preflight: func(context.Context, ResumeTarget) error { preflights.Add(1); return nil },
		resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
			resumes.Add(1)
			results <- clock.Now()
			return RunResult{InvocationID: resumedInvocation}, nil
		},
	}
	server, _ := startTestServer(t, opts)
	timer := awaitValue(t, clock.created)
	clock.advance(-time.Hour)
	timer.tick <- until // a tick that was already delivered before the clock moved
	next := awaitValue(t, clock.created)
	if next.deadline != until || preflights.Load() != 0 {
		t.Fatalf("early tick preflighted or rearmed at %v", next.deadline)
	}
	clock.advance(2 * time.Hour)
	retry := awaitValue(t, clock.created)
	if retry.deadline != until.Add(time.Minute) || preflights.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("busy workspace was not deferred at %v", retry.deadline)
	}
	job := awaitJob(t, server, firstJob, waiting)
	if job.NotBefore != until || job.Progress != "waiting for team workspace lock" {
		t.Fatalf("job after busy workspace = %+v", job)
	}
	locked.Store(false)
	clock.advance(time.Minute)
	if now := awaitValue(t, results); now.Before(until) {
		t.Fatalf("resume ran early at %v", now)
	}
	awaitJob(t, server, firstJob, finished)
	timer.tick <- until
	clock.advance(time.Hour)
	if preflights.Load() != 1 || resumes.Load() != 1 {
		t.Fatalf("preflights=%d, resumes=%d, want one each", preflights.Load(), resumes.Load())
	}
}

func TestCancellingWaitingQuotaJobLetsNextJobStart(t *testing.T) {
	opts := testOptions(t)
	clock := newTestClock()
	opts.Clock = clock
	seedWebJobs(t, opts,
		Job{ID: firstJob, State: waiting, NotBefore: clock.Now().Add(time.Hour), Outcome: "partial"},
		Job{ID: secondJob, State: queued},
	)
	initials := make(chan string, 2)
	var resumes atomic.Int32
	opts.Commands.Executor = testExecutor{
		initial: func(_ context.Context, job Job, _ func(Update)) (RunResult, error) {
			initials <- job.ID
			return RunResult{Outcome: "completed"}, nil
		},
		resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
			resumes.Add(1)
			return RunResult{}, nil
		},
	}
	server, _ := startTestServer(t, opts)
	awaitValue(t, clock.created)
	requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusOK)
	job := awaitJob(t, server, firstJob, cancelled)
	if !job.NotBefore.IsZero() || job.Outcome != "partial" {
		t.Fatalf("cancelled waiting job = %+v", job)
	}
	if got := awaitValue(t, initials); got != secondJob {
		t.Fatalf("first execution after cancellation = %s", got)
	}
	awaitJob(t, server, secondJob, finished)
	clock.advance(time.Hour)
	if resumes.Load() != 0 {
		t.Fatal("cancelled waiting job was resumed")
	}
}

func quotaInspector(until time.Time) func(context.Context, string, string) (InvocationStatus, error) {
	return func(_ context.Context, _, id string) (InvocationStatus, error) {
		switch id {
		case originalInvocation:
			return InvocationStatus{
				State: InvocationFinished, BranchID: "branch", RunID: "initial-run",
				Outcome: "partial", StopReason: "budget_exceeded", Result: "canonical initial", QuotaCooldownUntil: until,
			}, nil
		case resumedInvocation:
			return InvocationStatus{
				State: InvocationFinished, BranchID: "branch", RunID: "resumed-run", Outcome: "completed", Result: "canonical resume",
			}, nil
		default:
			return InvocationStatus{State: InvocationNotFound}, nil
		}
	}
}

func TestStartupReconcilesQuotaExitWithoutReusingAnUnknownResume(t *testing.T) {
	for _, tc := range []struct {
		name, invocation string
		state            jobState
		preflights       int32
	}{
		{name: "recorded cooldown exit", invocation: originalInvocation, state: waiting, preflights: 1},
		{name: "crash before resume identity", state: interrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			clock := newTestClock()
			opts.Clock = clock
			until := clock.Now().Add(time.Hour)
			seedWebJobs(t, opts, Job{
				ID: firstJob, State: running, InvocationID: tc.invocation,
				InitialInvocationID: originalInvocation,
			})
			var preflights, runs atomic.Int32
			opts.Commands.Executor = testExecutor{
				inspect:   quotaInspector(until),
				preflight: func(context.Context, ResumeTarget) error { preflights.Add(1); return nil },
				initial: func(context.Context, Job, func(Update)) (RunResult, error) {
					runs.Add(1)
					return RunResult{}, nil
				},
				resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
					runs.Add(1)
					return RunResult{}, nil
				},
			}
			server, _ := startTestServer(t, opts)
			job := awaitJob(t, server, firstJob, tc.state)
			if job.Acknowledged || preflights.Load() != tc.preflights || runs.Load() != 0 {
				t.Fatalf("reconciled job=%+v, preflights=%d, executions=%d", job, preflights.Load(), runs.Load())
			}
		})
	}
}

func TestResumeStdoutFallbackDoesNotAttributeResultToPreviousRun(t *testing.T) {
	opts := testOptions(t)
	clock := newTestClock()
	opts.Clock = clock
	seedWebJobs(t, opts, Job{
		ID: firstJob, State: waiting, NotBefore: clock.Now(), Outcome: "partial",
		InvocationID: originalInvocation, InitialInvocationID: originalInvocation,
		BranchID: "branch", RunID: "initial-run", Result: "old result",
	})
	opts.Commands.Executor = testExecutor{
		inspect: func(_ context.Context, _, invocation string) (InvocationStatus, error) {
			if invocation != "" {
				return InvocationStatus{}, errors.New("could not read latest invocation")
			}
			return InvocationStatus{State: InvocationNotFound}, nil
		},
		resume: func(_ context.Context, target ResumeTarget, _ func(Update)) (RunResult, error) {
			if target.RunID != "initial-run" || target.BranchID != "branch" {
				return RunResult{}, errors.New("resume source was lost")
			}
			return RunResult{InvocationID: resumedInvocation, Outcome: "completed", Result: "new result"}, nil
		},
	}
	server, _ := startTestServer(t, opts)
	job := awaitJob(t, server, firstJob, finished)
	if job.InitialInvocationID != originalInvocation || job.InvocationID != resumedInvocation ||
		job.RunID != "" || job.BranchID != "" || job.Outcome != "completed" || job.Result != "new result" {
		t.Fatalf("stdout fallback job = %+v", job)
	}
}

func TestCancellingJobSettlesWithoutQuotaWaitAcrossShutdownAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           string
		inspectOutcome string
		wantState      jobState
		wantPreflights int32
	}{
		{name: "shutdown with quota cooldown", mode: "shutdown", inspectOutcome: "partial", wantState: finished},
		{name: "shutdown with cancelled outcome", mode: "shutdown", inspectOutcome: "cancelled", wantState: cancelled},
		{name: "startup reconcile with quota cooldown", mode: "reconcile", inspectOutcome: "partial", wantState: finished},
		{name: "startup reconcile with cancelled outcome", mode: "reconcile", inspectOutcome: "cancelled", wantState: cancelled},
		{name: "cancel committed during entry preflight", mode: "preflight_race", inspectOutcome: "partial", wantState: finished, wantPreflights: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			clock := newTestClock()
			opts.Clock = clock
			until := clock.Now().Add(time.Hour)

			var preflights, resumes atomic.Int32
			inspect := func(ctx context.Context, team, id string) (InvocationStatus, error) {
				status, err := quotaInspector(until)(ctx, team, id)
				if id == originalInvocation && tc.inspectOutcome == "cancelled" {
					status.Outcome = "cancelled"
					status.StopReason = ""
					status.QuotaCooldownUntil = time.Time{}
				}
				return status, err
			}

			switch tc.mode {
			case "reconcile":
				seedWebJobs(t, opts, Job{
					ID: firstJob, State: cancelling,
					InvocationID: originalInvocation, InitialInvocationID: originalInvocation,
				})
				opts.Commands.Executor = testExecutor{
					inspect:   inspect,
					preflight: func(context.Context, ResumeTarget) error { preflights.Add(1); return nil },
					resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
						resumes.Add(1)
						return RunResult{}, nil
					},
				}
				server, _ := startTestServer(t, opts)
				job := awaitJob(t, server, firstJob, tc.wantState)
				clock.advance(2 * time.Hour)
				if job.Outcome != tc.inspectOutcome || preflights.Load() != tc.wantPreflights || resumes.Load() != 0 {
					t.Fatalf("reconciled cancelling job = %+v, preflights=%d, resumes=%d", job, preflights.Load(), resumes.Load())
				}
			case "shutdown":
				started := make(chan struct{})
				exit := make(chan struct{})
				release := sync.OnceFunc(func() { close(exit) })
				t.Cleanup(release)
				opts.Commands.Executor = testExecutor{
					initial: func(_ context.Context, _ Job, update func(Update)) (RunResult, error) {
						update(Update{InvocationID: originalInvocation})
						close(started)
						<-exit
						return RunResult{InvocationID: originalInvocation, Outcome: tc.inspectOutcome}, nil
					},
					inspect:   inspect,
					preflight: func(context.Context, ResumeTarget) error { preflights.Add(1); return nil },
					resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
						resumes.Add(1)
						return RunResult{}, nil
					},
				}
				ctx, cancel := context.WithCancel(t.Context())
				server, err := New(ctx, opts)
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				t.Cleanup(func() {
					cancel()
					release()
					_ = server.Wait()
				})
				requireStatus(t, submitJob(t, server, firstJob, "cancel during shutdown"), http.StatusAccepted)
				awaitValue(t, started)
				requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusAccepted)
				cancel()
				release()
				if err := server.Wait(); err != nil {
					t.Fatal(err)
				}
				opts.Commands.Executor = testExecutor{
					inspect: inspect,
					resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
						resumes.Add(1)
						return RunResult{}, nil
					},
				}
				reopened, _ := startTestServer(t, opts)
				job := awaitJob(t, reopened, firstJob, tc.wantState)
				clock.advance(2 * time.Hour)
				if job.Outcome != tc.inspectOutcome || preflights.Load() != tc.wantPreflights || resumes.Load() != 0 {
					t.Fatalf("shutdown cancelling job = %+v, preflights=%d, resumes=%d", job, preflights.Load(), resumes.Load())
				}
			case "preflight_race":
				preflightEntered := make(chan struct{})
				releasePreflight := make(chan struct{})
				release := sync.OnceFunc(func() { close(releasePreflight) })
				t.Cleanup(release)
				opts.Commands.Executor = testExecutor{
					initial: func(_ context.Context, _ Job, update func(Update)) (RunResult, error) {
						update(Update{InvocationID: originalInvocation})
						return RunResult{InvocationID: originalInvocation, Outcome: "partial", StopReason: "budget_exceeded"}, nil
					},
					inspect: inspect,
					preflight: func(context.Context, ResumeTarget) error {
						preflights.Add(1)
						close(preflightEntered)
						<-releasePreflight
						return nil
					},
					resume: func(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
						resumes.Add(1)
						return RunResult{}, nil
					},
				}
				server, _ := startTestServer(t, opts)
				requireStatus(t, submitJob(t, server, firstJob, "cancel during preflight"), http.StatusAccepted)
				awaitValue(t, preflightEntered)
				requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusAccepted)
				release()
				job := awaitJob(t, server, firstJob, tc.wantState)
				clock.advance(2 * time.Hour)
				if job.Outcome != tc.inspectOutcome || preflights.Load() != tc.wantPreflights || resumes.Load() != 0 {
					t.Fatalf("preflight race cancelling job = %+v, preflights=%d, resumes=%d", job, preflights.Load(), resumes.Load())
				}
			}
		})
	}
}
