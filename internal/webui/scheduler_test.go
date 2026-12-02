package webui

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentJobSubmissionsDeduplicate(t *testing.T) {
	opts := testOptions(t)
	var runs atomic.Int32
	opts.Commands.Executor = testExecutor{initial: func(context.Context, Job, func(Update)) (RunResult, error) {
		runs.Add(1)
		return RunResult{Outcome: "completed"}, nil
	}}
	server, _ := startTestServer(t, opts)
	var callers sync.WaitGroup
	for range 100 {
		callers.Go(func() {
			response := webRequest(t.Context(), server, http.MethodPost, "/api/jobs", jobBody(firstJob, " same prompt "), true, true)
			if response.Code != http.StatusAccepted {
				t.Errorf("duplicate submission = %d: %s", response.Code, response.Body)
			}
		})
	}
	callers.Wait()
	awaitJob(t, server, firstJob, finished)
	requireStatus(t, submitJob(t, server, firstJob, "different prompt"), http.StatusConflict)
	if got := len(readJobs(t, server)); got != 1 || runs.Load() != 1 {
		t.Fatalf("jobs=%d, runs=%d", got, runs.Load())
	}
}

func TestJobsRunInSubmissionOrderAndEnforceQueueLimit(t *testing.T) {
	opts := testOptions(t)
	opts.Limits.MaxPendingJobs = 3
	entered := make(chan string, 3)
	finish := make(chan struct{})
	var active atomic.Int32
	opts.Commands.Executor = testExecutor{initial: func(ctx context.Context, job Job, _ func(Update)) (RunResult, error) {
		if active.Add(1) != 1 {
			t.Error("overlapping child execution")
		}
		defer active.Add(-1)
		entered <- job.ID
		select {
		case <-finish:
			return RunResult{Outcome: "completed"}, nil
		case <-ctx.Done():
			return RunResult{}, ctx.Err()
		}
	}}
	server, _ := startTestServer(t, opts)
	requireStatus(t, submitJob(t, server, firstJob, "a"), http.StatusAccepted)
	if got := awaitValue(t, entered); got != firstJob {
		t.Fatalf("first execution = %s", got)
	}
	requireStatus(t, submitJob(t, server, secondJob, "b"), http.StatusAccepted)
	requireStatus(t, submitJob(t, server, thirdJob, "c"), http.StatusAccepted)
	requireStatus(t, submitJob(t, server, "44444444-4444-4444-8444-444444444444", "d"), http.StatusConflict)
	awaitJob(t, server, secondJob, queued)
	awaitJob(t, server, thirdJob, queued)
	close(finish)
	for _, want := range []string{secondJob, thirdJob} {
		if got := awaitValue(t, entered); got != want {
			t.Fatalf("execution = %s, want %s", got, want)
		}
	}
	awaitJob(t, server, thirdJob, finished)
}

func TestQueuedJobsPersistAcrossRestart(t *testing.T) {
	opts := testOptions(t)
	checked := make(chan struct{}, 1)
	opts.Commands.Executor = testExecutor{
		inspect: func(context.Context, string, string) (InvocationStatus, error) {
			select {
			case checked <- struct{}{}:
			default:
			}
			return InvocationStatus{State: InvocationLeaseBusy}, nil
		},
		initial: func(context.Context, Job, func(Update)) (RunResult, error) {
			t.Error("executed while workspace lock was held")
			return RunResult{}, errors.New("unexpected run")
		},
	}
	server, stop := startTestServer(t, opts)
	requireStatus(t, submitJob(t, server, firstJob, "a"), http.StatusAccepted)
	requireStatus(t, submitJob(t, server, secondJob, "b"), http.StatusAccepted)
	awaitValue(t, checked)
	awaitJob(t, server, firstJob, queued)
	stop()

	executed := make(chan string, 2)
	opts.Commands.Executor = testExecutor{initial: func(_ context.Context, job Job, _ func(Update)) (RunResult, error) {
		executed <- job.ID
		return RunResult{Outcome: "completed"}, nil
	}}
	reopened, _ := startTestServer(t, opts)
	for _, want := range []string{firstJob, secondJob} {
		if got := awaitValue(t, executed); got != want {
			t.Fatalf("post-restart execution = %s, want %s", got, want)
		}
	}
	awaitJob(t, reopened, secondJob, finished)
}

func TestStartupReconcilesFinishedInvocationWithoutRerunning(t *testing.T) {
	opts := testOptions(t)
	seedWebJobs(t, opts, Job{ID: firstJob, State: running, InvocationID: "saved"})
	opts.Commands.Executor = testExecutor{
		initial: func(context.Context, Job, func(Update)) (RunResult, error) {
			t.Error("replayed the saved job")
			return RunResult{}, errors.New("unexpected run")
		},
		inspect: func(_ context.Context, _, invocation string) (InvocationStatus, error) {
			if invocation != "saved" {
				t.Errorf("inspection target = %q", invocation)
			}
			return InvocationStatus{
				State: InvocationFinished, RunID: "source", BranchID: "branch", Outcome: "partial",
				Result: "saved response",
			}, nil
		},
	}
	server, _ := startTestServer(t, opts)
	job := awaitJob(t, server, firstJob, finished)
	if job.RunID != "source" || job.BranchID != "branch" || job.Outcome != "partial" || job.Result != "saved response" {
		t.Fatalf("reconciled job = %+v", job)
	}
}

func TestInterruptedJobRequiresAcknowledgement(t *testing.T) {
	for _, invocation := range []string{"", "begun"} {
		t.Run("invocation="+invocation, func(t *testing.T) {
			opts := testOptions(t)
			seedWebJobs(t, opts,
				Job{ID: firstJob, State: running, InvocationID: invocation, Prompt: "interrupted"},
				Job{ID: secondJob, State: queued, Prompt: "queued"},
			)
			var locked atomic.Bool
			executed := make(chan string, 2)
			opts.Commands.Executor = testExecutor{
				initial: func(_ context.Context, job Job, _ func(Update)) (RunResult, error) {
					executed <- job.ID
					return RunResult{Outcome: "completed"}, nil
				},
				inspect: func(_ context.Context, _, id string) (InvocationStatus, error) {
					switch {
					case locked.Load():
						return InvocationStatus{State: InvocationLeaseBusy}, nil
					case id == "begun":
						return InvocationStatus{State: InvocationUnfinished}, nil
					default:
						return InvocationStatus{State: InvocationNotFound}, nil
					}
				},
			}
			server, stop := startTestServer(t, opts)
			if got := awaitJob(t, server, firstJob, interrupted); got.Acknowledged {
				t.Fatalf("unexpected auto acknowledgment: %+v", got)
			}
			awaitJob(t, server, secondJob, queued)
			requireStatus(t, submitJob(t, server, thirdJob, "blocked"), http.StatusConflict)
			stop()

			opts.Acknowledge = true
			locked.Store(true)
			assertStartupRejected(t, opts, "workspace lock")
			locked.Store(false)
			reopened, _ := startTestServer(t, opts)
			if got := awaitValue(t, executed); got != secondJob {
				t.Fatalf("acknowledgment replayed %s", got)
			}
			if got := awaitJob(t, reopened, firstJob, interrupted); !got.Acknowledged {
				t.Fatalf("acknowledgment was not persisted: %+v", got)
			}
			awaitJob(t, reopened, secondJob, finished)
		})
	}
}

func TestBusyWorkspaceRetriesWithoutLaunching(t *testing.T) {
	opts := testOptions(t)
	opts.Limits.LeaseRetryInterval = time.Minute
	clock := newTestClock()
	opts.Clock = clock
	seedWebJobs(t, opts, Job{ID: firstJob, State: running, InvocationID: "pending"})
	var locked atomic.Bool
	locked.Store(true)
	started := make(chan string, 1)
	opts.Commands.Executor = testExecutor{
		inspect: func(_ context.Context, _, id string) (InvocationStatus, error) {
			if locked.Load() {
				return InvocationStatus{State: InvocationLeaseBusy}, nil
			}
			if id != "" {
				return InvocationStatus{State: InvocationFinished, Outcome: "completed"}, nil
			}
			return InvocationStatus{State: InvocationNotFound}, nil
		},
		initial: func(_ context.Context, job Job, _ func(Update)) (RunResult, error) {
			started <- job.ID
			return RunResult{Outcome: "completed"}, nil
		},
	}
	assertStartupRejected(t, opts, "workspace lock")
	locked.Store(false)
	server, stop := startTestServer(t, opts)
	awaitJob(t, server, firstJob, finished)
	stop()

	seedWebJobs(t, opts, Job{ID: secondJob, State: queued})
	locked.Store(true)
	server, _ = startTestServer(t, opts)
	timer := awaitValue(t, clock.created)
	if got := awaitJob(t, server, secondJob, queued); got.Progress != "waiting for team workspace lock" {
		t.Fatalf("held workspace status = %+v", got)
	}
	locked.Store(false)
	clock.advance(time.Minute)
	if got := awaitValue(t, started); got != secondJob {
		t.Fatalf("retried job = %s", got)
	}
	if timer.deadline != clock.Now() {
		t.Fatal("lease retry used the wrong delay")
	}
	awaitJob(t, server, secondJob, finished)
}

func TestWebJobCancellationWaitsForChildAndResolvesCompletionRace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     InvocationStatus
		want       jobState
		outcome    string
		inspectErr error
	}{
		{name: "child stops", status: InvocationStatus{State: InvocationNotFound}, want: cancelled},
		{name: "runtime records cancellation", status: InvocationStatus{State: InvocationFinished, Outcome: "cancelled"}, want: cancelled, outcome: "cancelled"},
		{name: "completion wins", status: InvocationStatus{State: InvocationFinished, Outcome: "completed"}, want: finished, outcome: "completed"},
		{name: "orphan lease", status: InvocationStatus{State: InvocationLeaseBusy}, want: interrupted},
		{name: "inspection error", inspectErr: errors.New("event journal unavailable"), want: interrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			entered := make(chan string, 3)
			cancelSeen := make(chan struct{})
			exited := make(chan struct{})
			release := sync.OnceFunc(func() { close(exited) })
			opts.Commands.Executor = testExecutor{
				initial: func(ctx context.Context, job Job, update func(Update)) (RunResult, error) {
					if job.ID != firstJob {
						entered <- job.ID
						return RunResult{Outcome: "completed"}, nil
					}
					update(Update{InvocationID: "live"})
					entered <- job.ID
					<-ctx.Done()
					close(cancelSeen)
					select {
					case <-exited:
					case <-t.Context().Done():
					}
					return RunResult{}, ctx.Err()
				},
				inspect: func(_ context.Context, _, invocation string) (InvocationStatus, error) {
					if invocation == "live" {
						return tc.status, tc.inspectErr
					}
					return InvocationStatus{State: InvocationNotFound}, nil
				},
			}
			server, _ := startTestServer(t, opts)
			defer release()
			requireStatus(t, submitJob(t, server, firstJob, "in progress"), http.StatusAccepted)
			if got := awaitValue(t, entered); got != firstJob {
				t.Fatalf("running job = %s", got)
			}
			requireStatus(t, submitJob(t, server, secondJob, "cancel while queued"), http.StatusAccepted)
			requireStatus(t, submitJob(t, server, thirdJob, "next job"), http.StatusAccepted)
			requireStatus(t, cancelTestJob(t, server, secondJob), http.StatusOK)
			awaitJob(t, server, secondJob, cancelled)
			requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusAccepted)
			awaitValue(t, cancelSeen)
			requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusOK)
			awaitJob(t, server, firstJob, cancelling)
			awaitJob(t, server, thirdJob, queued)

			release()
			if actual := awaitJob(t, server, firstJob, tc.want); actual.Outcome != tc.outcome {
				t.Fatalf("completed cancelled job = %+v", actual)
			}
			if tc.want != interrupted {
				if got := awaitValue(t, entered); got != thirdJob {
					t.Fatalf("execution after cancellation = %s", got)
				}
				awaitJob(t, server, thirdJob, finished)
			}
			requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusOK)
		})
	}
}

func TestShutdownDrainsAndRecordsUncertainExit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       InvocationStatus
		want         jobState
		acknowledged bool
		outcome      string
	}{
		{name: "lease released", status: InvocationStatus{State: InvocationUnfinished}, want: interrupted, acknowledged: true},
		{name: "lease still held", status: InvocationStatus{State: InvocationLeaseBusy}, want: interrupted},
		{name: "runtime finished", status: InvocationStatus{State: InvocationFinished, Outcome: "completed"}, want: finished, outcome: "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			started, cancelledChild, exit := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(exit) })
			waited := make(chan error, 1)
			opts.Commands.Executor = testExecutor{
				initial: func(ctx context.Context, _ Job, update func(Update)) (RunResult, error) {
					update(Update{InvocationID: "initial"})
					close(started)
					<-ctx.Done()
					close(cancelledChild)
					<-exit
					return RunResult{Outcome: "partial"}, nil
				},
				inspect: func(_ context.Context, _, id string) (InvocationStatus, error) {
					if id == "initial" {
						return tc.status, nil
					}
					return InvocationStatus{State: InvocationNotFound}, nil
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
				if err := server.Wait(); err != nil {
					t.Error(err)
				}
			})
			requireStatus(t, submitJob(t, server, firstJob, "first subject"), http.StatusAccepted)
			awaitValue(t, started)
			cancel()
			awaitValue(t, cancelledChild)
			go func() { waited <- server.Wait() }()
			select {
			case <-server.Done():
				t.Fatal("server returned while the child was still running")
			default:
			}
			release()
			if err := awaitValue(t, waited); err != nil {
				t.Fatal(err)
			}
			opts.Commands.Executor = testExecutor{}
			restarted, _ := startTestServer(t, opts)
			job := awaitJob(t, restarted, firstJob, tc.want)
			if job.Acknowledged != tc.acknowledged || job.Outcome != tc.outcome || job.InvocationID != "initial" {
				t.Fatalf("job after shutdown = %+v", job)
			}
		})
	}
}

func TestCancellationCommittedDuringInspectionTakesEffect(t *testing.T) {
	opts := testOptions(t)
	inspecting, release := make(chan struct{}), make(chan struct{})
	finishInspection := sync.OnceFunc(func() { close(release) })
	defer finishInspection()
	opts.Commands.Executor = testExecutor{
		initial: func(context.Context, Job, func(Update)) (RunResult, error) {
			return RunResult{InvocationID: "live", Outcome: "completed"}, nil
		},
		inspect: func(_ context.Context, _, invocation string) (InvocationStatus, error) {
			if invocation != "" {
				close(inspecting)
				<-release
				return InvocationStatus{State: InvocationUnfinished}, nil
			}
			return InvocationStatus{State: InvocationNotFound}, nil
		},
	}
	server, _ := startTestServer(t, opts)
	requireStatus(t, submitJob(t, server, firstJob, "subject"), http.StatusAccepted)
	awaitValue(t, inspecting)
	requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusAccepted)
	finishInspection()
	if job := awaitJob(t, server, firstJob, cancelled); job.Outcome != "" || job.InvocationID != "live" {
		t.Fatalf("job did not reconcile against committed cancellation: %+v", job)
	}
}

func TestQueuedJobsRunOnlyForBoundProject(t *testing.T) {
	first := testOptions(t)
	second := first
	second.ProjectRoot = t.TempDir()
	seedWebJobs(t, first, Job{ID: firstJob, State: queued, Prompt: "first project"})
	seedWebJobs(t, second, Job{ID: firstJob, State: queued, Prompt: "second project"})

	initials := make(chan string, 2)
	executor := testExecutor{
		initial: func(_ context.Context, job Job, _ func(Update)) (RunResult, error) {
			initials <- job.Prompt
			return RunResult{Outcome: "completed"}, nil
		},
	}
	for _, opts := range []Options{first, second} {
		opts.Commands.Executor = executor
		server, stop := startTestServer(t, opts)
		job := awaitJob(t, server, firstJob, finished)
		if got := awaitValue(t, initials); got != job.Prompt {
			t.Fatalf("executed prompt = %q, stored prompt = %q", got, job.Prompt)
		}
		if got := len(readJobs(t, server)); got != 1 {
			t.Fatalf("bound project returned %d jobs", got)
		}
		stop()
	}
	if len(initials) != 0 {
		t.Fatal("serve launched a job in another project")
	}
}
