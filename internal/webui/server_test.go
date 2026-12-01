package webui

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	testPassword = "local-test-password"
	firstJob     = "11111111-1111-4111-8111-111111111111"
	secondJob    = "22222222-2222-4222-8222-222222222222"
)

func TestPersonalWebTaskLifecycle(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	dir, project := t.TempDir(), t.TempDir()
	server, err := New(t.Context(), Options{StateDir: dir, ProjectRoot: project, Password: testPassword, Commands: Commands{
		Teams: func(context.Context) ([]string, error) { return []string{"alpha", "beta"}, nil },
		Executor: testExecutor{initial: func(ctx context.Context, _ Job, update func(Update)) (RunResult, error) {
			update(Update{InvocationID: "invocation", Progress: "verifying"})
			close(started)
			select {
			case <-finish:
				return RunResult{Outcome: "partial", Result: "saved answer"}, nil
			case <-ctx.Done():
				return RunResult{}, ctx.Err()
			}
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}

	requestContext, cancel := context.WithCancel(t.Context())
	defer cancel()
	submit := func(id string) *httptest.ResponseRecorder {
		return webRequest(requestContext, server, http.MethodPost, "/api/jobs",
			`{"id":"`+id+`","team":"alpha","prompt":"Inspect results"}`, true, true)
	}
	if response := submit(firstJob); response.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", response.Code, response.Body)
	}
	<-started
	if response := submit(firstJob); response.Code != http.StatusAccepted {
		t.Fatalf("duplicate: %d %s", response.Code, response.Body)
	}
	if response := submit(secondJob); response.Code != http.StatusConflict {
		t.Fatalf("concurrent submission: %d %s", response.Code, response.Body)
	}
	cancel()
	if jobs := readJobs(t, server); len(jobs) != 1 || jobs[0].Progress != "verifying" {
		t.Fatalf("reconnected jobs = %+v", jobs)
	}

	close(finish)
	server.Wait()
	reopened, err := New(t.Context(), Options{StateDir: dir, ProjectRoot: project, Password: testPassword})
	if err != nil {
		t.Fatal(err)
	}
	jobs := readJobs(t, reopened)
	if len(jobs) != 1 || jobs[0].Outcome != "partial" || jobs[0].Result != "saved answer" || jobs[0].InvocationID != "invocation" {
		t.Fatalf("stored jobs = %+v", jobs)
	}
}

func TestPersonalWebHistoryAndRequestGuards(t *testing.T) {
	var arguments []string
	server, err := New(t.Context(), Options{StateDir: t.TempDir(), ProjectRoot: t.TempDir(), Password: testPassword, Commands: Commands{
		Results: func(_ context.Context, args []string) (json.RawMessage, error) {
			arguments = args
			return json.RawMessage(`{"results":[{"team":"alpha"},{"team":"beta"}]}`), nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	response := webRequest(t.Context(), server, http.MethodGet, "/api/results?operation=runs", "", false, false)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated history: %d", response.Code)
	}
	response = webRequest(t.Context(), server, http.MethodPost, "/api/jobs", "{}", true, false)
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin submission: %d", response.Code)
	}
	response = webRequest(t.Context(), server, http.MethodPost, "/api/jobs", "{} trailing", true, true)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("malformed submission: %d", response.Code)
	}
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

func TestInterruptedJobRequiresAcknowledgement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := filepath.Join(t.TempDir(), "jobs.json")
	store, err := openJobs(ctx, path, func(ctx context.Context, _ Job, _ func(Update)) (RunResult, error) {
		<-ctx.Done()
		return RunResult{}, ctx.Err()
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.start(Job{ID: firstJob}); err != nil {
		t.Fatal(err)
	}
	locked, err := openJobs(t.Context(), path, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if locked.list()[0].State != "interrupted" {
		t.Fatal("lost the interrupted job")
	}
	if _, err = locked.start(Job{ID: secondJob}); err == nil {
		t.Fatal("accepted a new job with unknown process state")
	}
	cancel()
	store.wait()
	if err = store.save([]Job{{ID: firstJob, State: "running"}}); err != nil {
		t.Fatal(err)
	}
	reopened, err := openJobs(t.Context(), path, nil, true)
	if err != nil || reopened.saveErr != nil || reopened.list()[0].State != "interrupted" {
		t.Fatalf("did not acknowledge interruption: %v", err)
	}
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

func readJobs(t *testing.T, server http.Handler) []Job {
	t.Helper()
	response := webRequest(t.Context(), server, http.MethodGet, "/api/jobs", "", true, false)
	var jobs []Job
	if err := json.Unmarshal(response.Body.Bytes(), &jobs); err != nil || response.Code != http.StatusOK {
		t.Fatalf("list jobs: %d %s (%v)", response.Code, response.Body, err)
	}
	return jobs
}

func TestInterruptedJobBlocksOtherProjects(t *testing.T) {
	dir := t.TempDir()
	firstProject, secondProject := t.TempDir(), t.TempDir()
	firstPath := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(firstProject))))
	stored, err := openJobs(t.Context(), firstPath, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.save([]Job{{ID: firstJob, State: "running"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), Options{StateDir: dir, ProjectRoot: secondProject, Password: testPassword, Acknowledge: true}); err == nil || !strings.Contains(err.Error(), "another project") {
		t.Fatalf("starting in another project must reject an unacknowledged run, got %v", err)
	}
	recovered, err := New(t.Context(), Options{StateDir: dir, ProjectRoot: firstProject, Password: testPassword, Acknowledge: true})
	if err != nil {
		t.Fatal(err)
	}
	if items := readJobs(t, recovered); len(items) != 1 || items[0].State != "interrupted" {
		t.Fatalf("acknowledged jobs = %+v", items)
	}
	if _, err := New(t.Context(), Options{StateDir: dir, ProjectRoot: secondProject, Password: testPassword}); err != nil {
		t.Fatalf("starting another project after acknowledgment: %v", err)
	}
}

type testExecutor struct {
	initial func(context.Context, Job, func(Update)) (RunResult, error)
}

func (e testExecutor) RunInitial(ctx context.Context, job Job, update func(Update)) (RunResult, error) {
	return e.initial(ctx, job, update)
}

func (testExecutor) PreflightResume(context.Context, ResumeTarget) error {
	return nil
}

func (testExecutor) RunResume(context.Context, ResumeTarget, func(Update)) (RunResult, error) {
	return RunResult{}, nil
}

func (testExecutor) InspectInvocation(context.Context, string, string) (InvocationStatus, error) {
	return InvocationStatus{State: InvocationNotFound}, nil
}
