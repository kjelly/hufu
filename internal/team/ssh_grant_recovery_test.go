package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/kjelly/hufu/internal/sshpolicy"
)

// The parent owns the SSH servers, ephemeral keys, grant and workspace.
// Killing the child leaves only the durable authorization and Hufu journals.
func TestSSHBatchGrantInterruption(t *testing.T) {
	if stage := os.Getenv("HUFU_TEST_BATCH_CRASH"); stage != "" {
		interruptSSHBatch(t, stage)
		return
	}
	for _, stage := range []string{"intent", "sent", "dispatch", "verified", "read-budget"} {
		t.Run(stage, func(t *testing.T) {
			original, p, hosts, _ := batchFixture(t, "")
			g := grantFixture(t, p, stage == "read-budget")
			installSSHGrant(t, g)
			s := original.session
			if err := original.Close(); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSSHBatchGrantInterruption$")
			cmd.Env = append(os.Environ(), "HUFU_TEST_BATCH_CRASH="+stage, "HUFU_TEST_BATCH_WORK="+s.Workspace, "HUFU_TEST_BATCH_SUBJECT="+s.Scope.SubjectRoot, "HUFU_TEST_BATCH_POLICY="+string(raw), "TMPDIR="+t.TempDir())
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 42 {
				t.Fatalf("crash not reached %v %.1200s", err, out)
			}
			restore := func() (*Coordinator, context.Context) {
				source, err := ReadResumeSource(s.Workspace, "", "")
				if err != nil {
					t.Fatal(err)
				}
				next := sshDiagnosticCoordinator(t, cloneSession(s, s.Workspace), p)
				unattendedBatch(t, next, g.Batch)
				if err := next.AuthorizeSessionRestore(source); err != nil {
					t.Fatal(err)
				}
				next.SetSessionData(source.Session)
				ctx, end := next.beginInvocationExecutionRun(t.Context())
				t.Cleanup(end)
				if err := next.AdmitExecutionPolicy(); err != nil {
					t.Fatal(err)
				}
				if err := next.selectRecoveryRunInputSnapshot(next.RunInputSnapshot()); err != nil {
					t.Fatal(err)
				}
				return next, ctx
			}
			next, ctx := restore()
			n := hosts[0].connections.Load()
			if stage == "intent" {
				// Two independent stores restore the very same consumed grant.
				// A reservation loser can stop before the guard read.
				second, otherCtx := restore()
				done := make(chan error, 1)
				go func() { done <- second.reconcileSSHIntent(otherCtx) }()
				err = next.reconcileSSHIntent(ctx)
				otherErr := <-done
				calls := hosts[0].connections.Load() - n
				if err == nil || otherErr == nil || calls < 1 || calls > 2 || hosts[0].restarts.Load() != 0 || hosts[1].connections.Load() != 0 {
					t.Fatalf("unresolved %v %v", err, hosts[0].calls())
				}
				return
			}
			err = next.reconcileSSHIntent(ctx)
			if stage == "read-budget" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := next.ExecuteTasks(ctx, []TaskDef{changeTask("inspector", "baseline-1")}); err == nil || hosts[0].connections.Load() != n {
					t.Fatalf("read budget reset: %v %v", err, hosts[0].calls())
				}
				return
			}
			if err != nil {
				t.Fatalf("resume %v, calls %v", err, hosts[0].calls())
			}
			if stage != "verified" {
				runDiagnosticTask(t, ctx, next, "verifier", "check-1")
			}
			runDiagnosticTask(t, ctx, next, "inspector", "baseline-2")
			runDiagnosticTask(t, ctx, next, "scope-resolver", "complete")
			runDiagnosticTask(t, ctx, next, "scope-resolver", "report")
			if hosts[0].restarts.Load() != 1 || hosts[1].connections.Load() != 1 || hosts[1].restarts.Load() != 0 || stage == "verified" && hosts[0].connections.Load() != n {
				t.Fatalf("replayed or incomplete %v %v", hosts[0].calls(), hosts[1].calls())
			}
		})
	}
}

func interruptSSHBatch(t *testing.T, stage string) {
	t.Helper()
	p := new(sshpolicy.OperatorPolicy)
	if err := json.Unmarshal([]byte(os.Getenv("HUFU_TEST_BATCH_POLICY")), p); err != nil {
		t.Fatal(err)
	}
	s, err := LoadTeam(sshBatchTeam, nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	s.Workspace = os.Getenv("HUFU_TEST_BATCH_WORK")
	if err := s.SetCompatibilityWorkspaceScope(os.Getenv("HUFU_TEST_BATCH_SUBJECT")); err != nil {
		t.Fatal(err)
	}
	s.Config.WorkerModel, s.Config.CoordinatorModel = "ollama/fixture", "ollama/fixture"
	g, _, err := readSSHGrant()
	if err != nil {
		t.Fatal(err)
	}
	c := sshDiagnosticCoordinator(t, s, p)
	unattendedBatch(t, c, g.Batch)
	ctx, end := beginBatch(t, c)
	defer end()
	runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
	switch stage {
	case "intent":
		store := c.EventStore()
		key := fmt.Sprintf("%s:1:node-a", sshIntentKey(c.RunInputSnapshot().ID))
		store.lock()
		store.commitHook = func() error {
			if store.cachedEvents[len(store.cachedEvents)-1].IdempotencyKey == key {
				os.Exit(42)
			}
			return nil
		}
		store.release()
	case "sent":
		c.restrictedSSH.Observer = func(r sshpolicy.DecisionRecord) {
			if r.OperationID == "restart_service" && r.Outcome == sshpolicy.OutcomeExecutedSuccess {
				os.Exit(42)
			}
		}
	case "read-budget":
		task := TaskDef{RunInputSnapshotID: c.RunInputSnapshot().ID}
		for i := range 3 {
			if err := c.reserveSSHRead(ctx, task, "read", i+1, "baseline-1", 3); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(42)
	}
	if err := batchDispatch(t, ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	if stage == "dispatch" {
		os.Exit(42)
	}
	runDiagnosticTask(t, ctx, c, "verifier", "check-1")
	if stage == "verified" {
		os.Exit(42)
	}
	t.Fatal("missed interruption")
}
