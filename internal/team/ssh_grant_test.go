package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

func grantFixture(t *testing.T, p *sshpolicy.OperatorPolicy, read bool) sshBatchGrant {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	inv, digest, err := sshpolicy.LoadInventoryFile(p.InventoryPath)
	if err != nil {
		t.Fatal(err)
	}
	uid, limit, healthy := os.Geteuid(), 1, true
	g := sshBatchGrant{ID: "lab-1", UID: &uid, Start: time.Now().UTC().Add(-time.Minute), End: time.Now().UTC().Add(10 * time.Minute), Environment: "lab", Version: inv.Version, Digest: digest, MaxHosts: 2, MaxChanges: &limit}
	cpu := sshBatchEntry{Target: "node-b", Operation: "cpu", Params: map[string]any{}}
	first := sshBatchEntry{Target: "node-a", Operation: "restart_service", Params: map[string]any{"service_id": "web"}}
	if read {
		first.Operation, first.Params = "cpu", map[string]any{}
		limit = 0
	} else {
		g.Changes = map[string]sshChangeGrant{"node-a": {Instance: "instance-0", Healthy: &healthy, Verify: "new_running_healthy", Seconds: 120}}
	}
	g.Batch = []sshBatchEntry{first, cpu}
	return g
}

func installSSHGrant(t *testing.T, g sshBatchGrant) string {
	t.Helper()
	root, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "hufu", "ssh-grants")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "active.json")
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func unattendedBatch(t *testing.T, c *Coordinator, entries []sshBatchEntry) {
	t.Helper()
	c.SetUnattended(true)
	t.Cleanup(func() { c.SetUnattended(false) })
	tools.SetOnAskUserTUI(func(context.Context, string, string, []tools.AskUserTUIOption, bool) (string, bool) {
		t.Error("prompted in unattended mode")
		return "", false
	})
	t.Cleanup(func() { tools.SetOnAskUserTUI(nil) })
	raw, _ := json.Marshal(entries)
	c.SetRunInputAssignments([]RunInputAssignment{{Name: "batch", Source: RunInputSourceFile, RawValue: raw}})
	c.initialPrompt = "Process approved batch"
}

func TestSSHBatchGrantAdmission(t *testing.T) {
	for _, scenario := range []string{"absent", "expired", "future", "wrong-uid", "order", "policy", "inventory", "hosts", "changes", "no-approval", "public", "revoked", "legacy", "precondition", "window"} {
		t.Run(scenario, func(t *testing.T) {
			c, p, hosts, _ := batchFixture(t, "guard-"+scenario)
			g := grantFixture(t, p, false)
			unattendedBatch(t, c, g.Batch)
			switch scenario {
			case "expired":
				g.End = time.Now().Add(-time.Second)
			case "future":
				g.Start = time.Now().Add(time.Minute)
			case "wrong-uid":
				*g.UID++
			case "order":
				slices.Reverse(g.Batch)
			case "policy":
				g.Version = "other"
			case "inventory":
				g.Digest = "other"
			case "hosts":
				g.MaxHosts = 1
			case "changes":
				*g.MaxChanges = 0
			case "no-approval":
				g.Changes = nil
			case "precondition":
				*g.Changes["node-a"].Healthy = false
			case "window":
				g.End = time.Now().Add(time.Minute)
			}
			path := installSSHGrant(t, g)
			if scenario == "public" {
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "absent" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			ctx, end := beginBatch(t, c)
			defer end()
			_, err := c.ExecuteTasks(ctx, []TaskDef{changeTask("scope-resolver", "scope")})
			want := int32(0)
			switch scenario {
			case "revoked", "legacy":
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "revoked" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					want = 1
				}
				_, err = c.ExecuteTasks(ctx, []TaskDef{changeTask("inspector", "baseline-1")})
			case "precondition", "window":
				if err != nil {
					t.Fatal(err)
				}
				want = 1
				err = batchDispatch(t, ctx, c, 1)
			}
			if scenario == "precondition" && err != nil {
				c.finalizePublicInvocationFailure(err)
				var report sshBatchReport
				if json.Unmarshal([]byte(c.LastRunResult().Response), &report) != nil || len(report.Hosts) != 2 || report.Hosts[0].LastState == nil || report.Hosts[0].LastState.Instance != "instance-0" || report.Hosts[0].Receipt == "" || report.Hosts[0].Intent != "" {
					t.Fatal("missing pre-intent baseline")
				}
			}
			if err == nil || hosts[0].connections.Load() != want || hosts[0].restarts.Load() != 0 || hosts[1].connections.Load() != 0 {
				t.Fatalf("refusal %v, calls %v %v", err, hosts[0].calls(), hosts[1].calls())
			}
		})
	}
}

func TestSSHBatchGrantWorkflow(t *testing.T) {
	for _, scenario := range []string{"read", "once", "transient", "restart", "unhealthy", "missing", "conflict", "lost", "cancel", "revoke-before-send"} {
		t.Run(scenario, func(t *testing.T) {
			c, p, hosts, trace := batchFixture(t, "guard-"+scenario)
			read := scenario == "read" || scenario == "once" || scenario == "transient"
			g := grantFixture(t, p, read)
			path := installSSHGrant(t, g)
			unattendedBatch(t, c, g.Batch)
			ctx, end := beginBatch(t, c)
			defer end()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
			var err error
			if scenario == "revoke-before-send" || scenario == "cancel" {
				c.restrictedSSH.Observer = func(r sshpolicy.DecisionRecord) {
					if r.OperationID == "service_status" && len(hosts[0].calls()) == 2 {
						if scenario == "cancel" {
							cancel()
						} else if e := os.Remove(path); e != nil {
							t.Error(e)
						}
					}
				}
			}
			if read {
				_, err = c.ExecuteTasks(ctx, []TaskDef{changeTask("inspector", "baseline-1")})
			} else {
				err = batchRestart(t, ctx, c, 1)
			}
			success := scenario == "restart" || scenario == "read" || scenario == "once" || scenario == "lost"
			if success != (err == nil) {
				t.Fatalf("execution %v, calls %v", err, hosts[0].calls())
			}
			if success {
				runDiagnosticTask(t, ctx, c, "inspector", "baseline-2")
				runDiagnosticTask(t, ctx, c, "scope-resolver", "complete")
				runDiagnosticTask(t, ctx, c, "scope-resolver", "report")
				finish, err := (&finishTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Input: `{"response":"done"}`})
				if err != nil || finish.IsError || !c.LastRunResult().GoalSatisfied {
					t.Fatalf("finish %v: %.500s", err, finish.Content)
				}
				replay, err := LoadCanonicalRunFinishedSnapshot(c.session.Workspace, c.LastRunResult().RunID)
				if err != nil || replay == nil || replay.Response != c.LastRunResult().Response {
					t.Fatalf("replay %v", err)
				}
			} else {
				c.finalizePublicInvocationFailure(err)
			}
			var report sshBatchReport
			if json.Unmarshal([]byte(c.LastRunResult().Response), &report) != nil || len(report.Hosts) != 2 || !success && (report.Resume == "" || report.Hosts[1].Status != "not_started") {
				t.Fatalf("report %s", c.LastRunResult().Response)
			}
			wantCalls, wantChanges := 4, 1
			switch scenario {
			case "read":
				wantCalls, wantChanges = 1, 0
			case "once", "cancel", "revoke-before-send":
				wantCalls, wantChanges = 2, 0
			case "transient":
				wantCalls, wantChanges = 3, 0
			}
			first := report.Hosts[0]
			if !read && (first.LastState == nil || first.Receipt == "") {
				t.Fatalf("missing observation %s", c.LastRunResult().Response)
			}
			if scenario == "unhealthy" && (first.Status != "failed" || first.LastState.Healthy || first.LastState.Instance != "instance-1") {
				t.Fatalf("stale failure handoff %s", c.LastRunResult().Response)
			}
			if wantChanges == 1 && (first.Request == "" || !success && scenario != "unhealthy" && first.Status != "unknown" || success && first.LastState.Instance != "instance-1") {
				t.Fatalf("no handoff %s", c.LastRunResult().Response)
			}
			var nextCalls int32
			if success {
				nextCalls = 1
			}
			trace.mu.Lock()
			defer trace.mu.Unlock()
			if trace.peak != 1 || int(hosts[0].connections.Load()) != wantCalls || int(hosts[0].restarts.Load()) != wantChanges || hosts[1].connections.Load() != nextCalls || hosts[1].restarts.Load()+hosts[2].connections.Load()+hosts[3].connections.Load() != 0 {
				t.Fatalf("calls %v %v changes %d", hosts[0].calls(), hosts[1].calls(), hosts[0].restarts.Load())
			}
		})
	}
}

func TestSSHGrantSingleUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "one.spent")
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			binding := fmt.Sprint(i)
			if claimSSHGrant(path, binding, true) == nil {
				wins.Add(1)
				if claimSSHGrant(path, binding, false) != nil || claimSSHGrant(path, "other", false) == nil {
					t.Error("wrong claim binding")
				}
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claims %d", wins.Load())
	}
}

func TestSSHBatchGrantNoAutomaticInverse(t *testing.T) {
	c, _, _, _ := batchFixture(t, "")
	c.SetUnattended(true)
	defer c.SetUnattended(false)
	c.SetRollback("true")
	if err := c.runRollback(t.Context()); err == nil {
		t.Fatal("unattended grant authorized a rollback command")
	}
}
