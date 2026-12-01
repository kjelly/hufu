package webui

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testPassword = "local-test-password"
	firstJob     = "11111111-1111-4111-8111-111111111111"
	secondJob    = "22222222-2222-4222-8222-222222222222"
	thirdJob     = "33333333-3333-4333-8333-333333333333"
)

func TestPersonalWebTaskLifecycle(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	opts := testOptions(t)
	opts.Commands.Executor = testExecutor{initial: func(ctx context.Context, _ Job, update func(Update)) (RunResult, error) {
		update(Update{InvocationID: "invocation", Progress: "verifying"})
		close(started)
		select {
		case <-finish:
			return RunResult{Outcome: "partial", Result: "saved answer"}, nil
		case <-ctx.Done():
			return RunResult{}, ctx.Err()
		}
	}}
	server, stop := startTestServer(t, opts)
	requestContext, cancel := context.WithCancel(t.Context())
	defer cancel()
	response := webRequest(requestContext, server, http.MethodPost, "/api/jobs", jobBody(firstJob, "Inspect results"), true, true)
	requireStatus(t, response, http.StatusAccepted)
	awaitValue(t, started)
	cancel()
	job := awaitJob(t, server, firstJob, running)
	if job.Progress != "verifying" || job.InvocationID != "invocation" || job.InitialInvocationID != "invocation" {
		t.Fatalf("reconnected job = %+v", job)
	}
	requireStatus(t, submitJob(t, server, firstJob, "Inspect results"), http.StatusAccepted)

	close(finish)
	awaitJob(t, server, firstJob, finished)
	stop()
	opts.Commands.Executor = testExecutor{}
	reopened, _ := startTestServer(t, opts)
	jobs := readJobs(t, reopened)
	if len(jobs) != 1 || jobs[0].Outcome != "partial" || jobs[0].Result != "saved answer" ||
		jobs[0].InvocationID != "invocation" || jobs[0].InitialInvocationID != "invocation" {
		t.Fatalf("stored jobs = %+v", jobs)
	}
}

func TestPersonalWebHistoryAndRequestGuards(t *testing.T) {
	var arguments []string
	opts := testOptions(t)
	opts.Commands.Results = func(_ context.Context, args []string) (json.RawMessage, error) {
		arguments = args
		return json.RawMessage(`{"results":[{"team":"alpha"},{"team":"beta"}]}`), nil
	}
	server, _ := startTestServer(t, opts)
	requireStatus(t, webRequest(t.Context(), server, http.MethodGet, "/api/results?operation=runs", "", false, false), http.StatusUnauthorized)
	for _, path := range []string{"/api/jobs", "/api/jobs/" + firstJob + "/cancel"} {
		requireStatus(t, webRequest(t.Context(), server, http.MethodPost, path, "{}", false, true), http.StatusUnauthorized)
		requireStatus(t, webRequest(t.Context(), server, http.MethodPost, path, "{}", true, false), http.StatusForbidden)
	}
	requireStatus(t, webRequest(t.Context(), server, http.MethodPost, "/api/jobs", "{} trailing", true, true), http.StatusBadRequest)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/jobs/"+firstJob+"/cancel", strings.NewReader("{}"))
	request.SetBasicAuth("hufu", testPassword)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Hufu-Request", "web")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	requireStatus(t, response, http.StatusForbidden)
	requireStatus(t, cancelTestJob(t, server, firstJob), http.StatusNotFound)

	response = webRequest(t.Context(), server, http.MethodGet, "/api/results?operation=runs", "", true, false)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "beta") ||
		!slices.Equal(arguments, []string{"results", "runs", "--all-branches", "--output", "json"}) {
		t.Fatalf("cross-team history: %d %s, args %v", response.Code, response.Body, arguments)
	}
	response = webRequest(t.Context(), server, http.MethodGet, "/api/results?operation=report&team=beta&id=res-123", "", true, false)
	if response.Code != http.StatusOK || !slices.Equal(arguments, []string{"results", "report", "--all-branches", "--output", "json", "--team=beta", "--", "res-123"}) {
		t.Fatalf("scoped report: %d %s, args %v", response.Code, response.Body, arguments)
	}
}

type testExecutor struct {
	initial   func(context.Context, Job, func(Update)) (RunResult, error)
	inspect   func(context.Context, string, string) (InvocationStatus, error)
	preflight func(context.Context, ResumeTarget) error
	resume    func(context.Context, ResumeTarget, func(Update)) (RunResult, error)
}

func (e testExecutor) RunInitial(ctx context.Context, job Job, update func(Update)) (RunResult, error) {
	if e.initial != nil {
		return e.initial(ctx, job, update)
	}
	return RunResult{Outcome: "completed"}, nil
}

func (e testExecutor) PreflightResume(ctx context.Context, target ResumeTarget) error {
	if e.preflight != nil {
		return e.preflight(ctx, target)
	}
	return nil
}

func (e testExecutor) RunResume(ctx context.Context, target ResumeTarget, update func(Update)) (RunResult, error) {
	if e.resume != nil {
		return e.resume(ctx, target, update)
	}
	return RunResult{Outcome: "completed"}, nil
}

func (e testExecutor) InspectInvocation(ctx context.Context, team, invocation string) (InvocationStatus, error) {
	if e.inspect != nil {
		return e.inspect(ctx, team, invocation)
	}
	return InvocationStatus{State: InvocationNotFound}, nil
}

func testOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		StateDir: t.TempDir(), ProjectRoot: t.TempDir(), Password: testPassword,
		Commands: Commands{
			Teams:    func(context.Context) ([]string, error) { return []string{"alpha", "beta"}, nil },
			Executor: testExecutor{},
		},
	}
}

func startTestServer(t *testing.T, opts Options) (*Server, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	server, err := New(ctx, opts)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := func() {
		cancel()
		if err := server.Wait(); err != nil {
			t.Errorf("Web server shutdown: %v", err)
		}
	}
	t.Cleanup(stop)
	return server, stop
}

func webRequest(ctx context.Context, server http.Handler, method, path, body string, auth, sameOrigin bool) *httptest.ResponseRecorder {
	request := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if auth {
		request.SetBasicAuth("hufu", testPassword)
	}
	if sameOrigin {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Hufu-Request", "web")
	}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func jobBody(id, prompt string) string {
	return fmt.Sprintf(`{"id":%q,"team":"alpha","prompt":%q}`, id, prompt)
}

func submitJob(t *testing.T, server *Server, id, prompt string) *httptest.ResponseRecorder {
	t.Helper()
	return webRequest(t.Context(), server, http.MethodPost, "/api/jobs", jobBody(id, prompt), true, true)
}

func cancelTestJob(t *testing.T, server *Server, id string) *httptest.ResponseRecorder {
	t.Helper()
	return webRequest(t.Context(), server, http.MethodPost, "/api/jobs/"+id+"/cancel", "{}", true, true)
}

func requireStatus(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("HTTP status = %d, want %d; body = %s", response.Code, want, response.Body)
	}
}

func readJobs(t *testing.T, server http.Handler) []Job {
	t.Helper()
	response := webRequest(t.Context(), server, http.MethodGet, "/api/jobs", "", true, false)
	requireStatus(t, response, http.StatusOK)
	var jobs []Job
	if err := json.Unmarshal(response.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("decode list jobs: %v", err)
	}
	return jobs
}

func awaitJob(t *testing.T, server *Server, id string, state jobState) Job {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		items := readJobs(t, server)
		for _, job := range items {
			if job.ID == id && job.State == state {
				return job
			}
		}
		select {
		case <-tick.C:
		case <-timer.C:
			t.Fatalf("job %s did not reach %s: %+v", id, state, items)
		}
	}
}

func awaitValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case value := <-ch:
		return value
	case <-timer.C:
		t.Fatal("timed out waiting for test event")
		var zero T
		return zero
	}
}

func seedWebJobs(t *testing.T, opts Options, jobs ...Job) {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = utcClock{}
	}
	if opts.Limits.MaxTerminalJobs == 0 {
		opts.Limits.MaxTerminalJobs = 200
	}
	store, err := openJobStore(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.db.Close() }()
	for _, job := range jobs {
		job.Team = "alpha"
		job.CreatedAt = opts.Clock.Now()
		hash := webRequestHash(job.Team, job.Prompt)
		if err := store.write(t.Context(), func(tx *sql.Tx) error { return store.insert(t.Context(), tx, job, hash) }); err != nil {
			t.Fatal(err)
		}
		if job.State == queued {
			continue
		}
		original, err := scanJob(store.db.QueryRowContext(t.Context(), jobSelect+" AND id = ?", store.projectHash, job.ID))
		if err != nil {
			t.Fatal(err)
		}
		original.Job = job
		applied, err := store.transition(t.Context(), original, queued)
		if err != nil || !applied {
			t.Fatalf("seed %s: applied=%t, err=%v", job.ID, applied, err)
		}
	}
}
