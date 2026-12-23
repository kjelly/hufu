package team

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/audit"
	"github.com/kjelly/hufu/internal/runtimestore"
)

func TestNewCoordinatorCompositionRootPartialInjection(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	session := &TeamSession{
		Workspace: workspace,
		Dir:       t.TempDir(),
		Config:    agent.TeamConfig{Name: "composition-test", GoalMode: "exploratory"},
	}
	injectedEvidence := &mockEvidenceService{}

	c, err := newCoordinator(coordinatorParams{Session: session, MaxConcurrent: 2}, RuntimeServices{
		Evidence: injectedEvidence,
	})
	if err != nil {
		t.Fatalf("newCoordinator failed: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if c.EvidenceService() != EvidenceService(injectedEvidence) {
		t.Fatal("partial injection did not install the requested EvidenceService")
	}
	services := c.RuntimeServices()
	if services.Planner == nil || services.SessionStore == nil || services.PolicyEngine == nil ||
		services.ContextCompiler == nil || services.AgentPool == nil || services.WorkflowEngine == nil ||
		services.EventJournal == nil || services.ToolResolver == nil || services.ModelRuntime == nil ||
		services.SubagentRegistry == nil || services.ExecutionRegistry == nil ||
		services.ExperienceProcessor == nil || services.TaskCache == nil || services.RepairController == nil {
		t.Fatalf("partial injection left a default service unset: %#v", services)
	}
	if len(c.coreTools) == 0 {
		t.Fatal("dependent tools were not initialized after service composition")
	}
}

func TestCoordinatorCloseIsConcurrentIdempotentAndReleasesOwnedResources(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	c, err := newCoordinator(coordinatorParams{Session: &TeamSession{
		Workspace: workspace,
		Dir:       t.TempDir(),
		Config:    agent.TeamConfig{Name: "close-test", GoalMode: "exploratory"},
	}}, RuntimeServices{})
	if err != nil {
		t.Fatalf("newCoordinator failed: %v", err)
	}
	c.initTaskJournal()
	c.initEventStore()

	const callers = 16
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() { errs <- c.Close() })
	}
	wg.Wait()
	close(errs)
	for closeErr := range errs {
		if closeErr != nil {
			t.Fatalf("Close returned an error: %v", closeErr)
		}
	}
	if got := audit.GetDefault(); got == c.auditLogger {
		t.Fatal("Close left the coordinator audit logger installed as the process default")
	}
	if open := openFileDescriptorsUnder(t, workspace); len(open) != 0 {
		t.Fatalf("Close leaked workspace resources: %v", open)
	}
}

func TestCoordinatorCloseWaitsForAsyncTasks(t *testing.T) {
	t.Parallel()
	c := &Coordinator{}
	started := make(chan struct{})
	release := make(chan struct{})
	c.asyncTasksWg.Go(func() {
		close(started)
		<-release
	})

	closeDone := make(chan error, 1)
	go func() { closeDone <- c.Close() }()
	<-started
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before async task completed: %v", err)
	default:
	}
	close(release)
	if err := <-closeDone; err != nil {
		t.Fatalf("Close returned an error after async task completed: %v", err)
	}
}

func TestCoordinatorCloseReleasesActiveContextPreflight(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	c, err := newCoordinator(coordinatorParams{Session: &TeamSession{
		Workspace: workspace,
		Dir:       t.TempDir(),
		Config:    agent.TeamConfig{Name: "close-preflight", GoalMode: "exploratory"},
	}}, RuntimeServices{})
	if err != nil {
		t.Fatalf("newCoordinator failed: %v", err)
	}
	if err := c.PrepareContextPreflightContext(t.Context()); err != nil {
		t.Fatalf("PrepareContextPreflightContext failed: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if c.invocationLeaseHeld {
		t.Fatal("Close left the context preflight invocation lease held")
	}
	if c.eventStore != nil {
		t.Fatal("Close left the context preflight event store attached")
	}
	if open := openFileDescriptorsUnder(t, workspace); len(open) != 0 {
		t.Fatalf("Close leaked preflight resources: %v", open)
	}
}

func TestCoordinatorAuditsStayWithOwner(t *testing.T) {
	c := newTestCoordinator(t, withTeamConfig(func(cfg *agent.TeamConfig) { cfg.GoalMode = "exploratory" }))
	c.sessionData = NewSession()
	logger, err := audit.NewAuditLogger(c.session.Workspace, c.session.Config.Name)
	if err != nil {
		t.Fatal(err)
	}
	c.auditLogger, c.ownsAuditLogger = logger, true
	otherDir := t.TempDir()
	other, err := audit.NewAuditLogger(otherDir, "other")
	if err != nil {
		t.Fatal(err)
	}
	previous := audit.GetDefault()
	audit.SetDefault(other)
	t.Cleanup(func() {
		audit.SetDefault(previous)
		_ = other.Close()
	})

	worker := scriptWorker(scriptedTurn{stream: func(_ context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if err := call.OnToolCall(fantasy.ToolCallContent{ToolName: "ssh", ToolCallID: "local", Input: "{}"}); err != nil {
			return nil, err
		}
		err := call.OnToolResult(fantasy.ToolResultContent{ToolName: "ssh", ToolCallID: "local", Result: fantasy.ToolResultOutputContentText{Text: "ok"}})
		return textAgentResult("done"), err
	}})
	if _, _, err := c.runAgentWithStatusAndHistory(t.Context(), worker, "worker", "audit", nil, &taskTiming{}); err != nil {
		t.Fatal(err)
	}
	report := dynamicInvocationDiagnosticsReporter(c, nil, nil, "worker", "task")
	report(DynamicToolInvocationEvent{Phase: "denied", LogicalTool: "lookup", ToolCallID: "remote"}, "{}", "denied")
	if err := c.SetAcceptance(""); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{c.session.Workspace, otherDir} {
		files, err := filepath.Glob(filepath.Join(dir, "logs", "audit", "*.jsonl"))
		if err != nil || len(files) != 1 {
			t.Fatalf("audit files in %s: %v, %v", dir, files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		if dir == c.session.Workspace {
			want = []string{audit.EventToolCall, audit.EventToolResult, audit.EventToolCall, audit.EventToolError, audit.EventAcceptanceModified}
		}
		for line := range strings.Lines(string(data)) {
			var event audit.ToolAction
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			got = append(got, event.Event)
		}
		if !slices.Equal(got, want) {
			t.Errorf("audit events in %s = %v, want %v", dir, got, want)
		}
	}
}

func TestCoordinatorCloseDoesNotReleaseAnotherCoordinatorResources(t *testing.T) {
	// This test observes the process-wide audit logger across calls.
	newNamedCoordinator := func(name string) *Coordinator {
		t.Helper()
		c, err := newCoordinator(coordinatorParams{Session: &TeamSession{
			Workspace: t.TempDir(),
			Dir:       t.TempDir(),
			Config:    agent.TeamConfig{Name: name, GoalMode: "exploratory"},
		}}, RuntimeServices{})
		if err != nil {
			t.Fatalf("newCoordinator(%s) failed: %v", name, err)
		}
		t.Cleanup(func() {
			if err := c.Close(); err != nil {
				t.Errorf("close coordinator %s: %v", name, err)
			}
		})
		return c
	}
	first := newNamedCoordinator("close-owner-first")
	second := newNamedCoordinator("close-owner-second")
	if got := audit.GetDefault(); got != second.auditLogger {
		t.Fatal("second coordinator audit logger is not the process default")
	}

	clone := &Coordinator{contextRepo: second.contextRepo, auditLogger: second.auditLogger}
	if err := clone.Close(); err != nil {
		t.Fatalf("non-owning clone Close failed: %v", err)
	}
	if _, err := second.contextRepo.Revision(t.Context()); err != nil {
		t.Fatalf("non-owning clone closed the parent context repository: %v", err)
	}
	if got := audit.GetDefault(); got != second.auditLogger {
		t.Fatal("non-owning clone detached the parent audit logger")
	}

	if err := first.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if got := audit.GetDefault(); got != second.auditLogger {
		t.Fatal("closing an older coordinator detached the newer default audit logger")
	}
	if err := second.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if got := audit.GetDefault(); got != nil {
		t.Fatal("closing the active coordinator left a default audit logger installed")
	}
}

func TestNewCoordinatorRejectsNilSession(t *testing.T) {
	t.Parallel()
	if _, err := newCoordinator(coordinatorParams{}, RuntimeServices{}); err == nil {
		t.Fatal("newCoordinator accepted a nil session")
	}
}

func TestNewCoordinatorErrorClosesOwnedResources(t *testing.T) {
	t.Parallel()
	if _, err := os.ReadDir("/proc/self/fd"); err != nil {
		t.Skip("open file descriptor inspection is unavailable")
	}
	workspace := t.TempDir()
	putRuntimeDocument(t, workspace, runtimestore.DocumentTerminalSessions, []byte("{invalid"))
	session := &TeamSession{
		Workspace: workspace,
		Dir:       t.TempDir(),
		Config:    agent.TeamConfig{Name: "constructor-error", GoalMode: "exploratory"},
	}

	if _, err := newCoordinator(coordinatorParams{Session: session}, RuntimeServices{}); err == nil {
		t.Fatal("newCoordinator succeeded with corrupt terminal session state")
	}
	if open := openFileDescriptorsUnder(t, workspace); len(open) != 0 {
		t.Fatalf("constructor error leaked workspace resources: %v", open)
	}
}

func openFileDescriptorsUnder(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	var open []string
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil && strings.HasPrefix(target, root+string(filepath.Separator)) {
			open = append(open, target)
		}
	}
	return open
}

// Exercise the production default reporter: maintenance never installs a UI.
func TestCoordinatorDefaultReporterTracksProgressAndStillCancelsStalls(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"status", "validation"} {
		t.Run(mode, func(t *testing.T) {
			c, err := newCoordinator(coordinatorParams{Session: &TeamSession{
				Workspace: t.TempDir(), Dir: t.TempDir(),
				Config: agent.TeamConfig{Name: "headless-progress", GoalMode: "exploratory"},
			}}, RuntimeServices{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			synctest.Test(t, func(t *testing.T) {
				lease, err := c.acquireInvocationLease(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer lease.release()
				ctx := c.beginContextPreflight(t.Context(), lease)
				defer c.CloseContextPreflight()
				progress := c.beginRuntimeValidation("result_recovery", "")
				defer progress.close()
				captured := c.reportStatus
				for i := range 4 {
					time.Sleep(2 * time.Minute)
					if ctx.Err() != nil {
						t.Fatalf("active headless invocation canceled: %v", context.Cause(ctx))
					}
					if mode == "validation" {
						progress.checked("verified source")
					} else if i%2 == 0 {
						c.report(c.newEvent("model_profile_resolved"))
					} else {
						captured(c.newEvent("text"))
					}
				}
				// A stall notification is not forward progress.
				time.Sleep(4 * time.Minute)
				c.report(c.newEvent(runStallEventType))
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				if !errors.Is(context.Cause(ctx), ErrInvocationStalled) {
					t.Fatalf("silent invocation cause = %v, want stalled", context.Cause(ctx))
				}
			})
		})
	}
}
