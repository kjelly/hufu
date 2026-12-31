package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
	"go.yaml.in/yaml/v3"
)

type sshBatchTrace struct {
	mu           sync.Mutex
	active, peak int
	order        []string
}

func (tr *sshBatchTrace) enter(id string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.active++
	tr.peak = max(tr.peak, tr.active)
	tr.order = append(tr.order, id)
}
func (tr *sshBatchTrace) leave() { tr.mu.Lock(); defer tr.mu.Unlock(); tr.active-- }

const sshBatchTeam = "../../.agent-teams/ssh-ops-batch"

func batchFixture(t *testing.T, scenario string) (*Coordinator, *sshpolicy.OperatorPolicy, []*diagnosticHost, *sshBatchTrace) {
	t.Helper()
	s, err := LoadTeam(sshBatchTeam, nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	s.Workspace = t.TempDir()
	if err := s.SetCompatibilityWorkspaceScope(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s.Config.WorkerModel = "ollama/fixture"
	s.Config.CoordinatorModel = "ollama/fixture"
	inv, _, err := sshpolicy.LoadInventoryFile(sshBatchTeam + "/docs/inventory.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d := inv.Targets[0]
	d.TargetID = "node-d"
	inv.Targets = append(inv.Targets, d)
	key, signer := diagnosticClient(t)
	p := &sshpolicy.OperatorPolicy{Enabled: true, MaxTargets: 3, InventoryPath: t.TempDir() + "/inventory.yaml", Credentials: map[string]string{"observer-key": key}}
	var hosts []*diagnosticHost
	var entries []sshBatchEntry
	tr := new(sshBatchTrace)
	for i := range inv.Targets {
		target := &inv.Targets[i]
		stall := ""
		if guard, ok := strings.CutPrefix(scenario, "guard-"); i == 0 && ok {
			stall = guard
		}
		if i == 0 && scenario == "unhealthy" || i == 1 && scenario == "lost" {
			stall = scenario
		}
		hosts = append(hosts, startDiagnosticHost(t, target, signer.PublicKey(), stall, tr))
		p.AllowedTargets = append(p.AllowedTargets, target.TargetID)
		if i < 3 {
			e := sshBatchEntry{Target: target.TargetID, Operation: "restart_service", Params: map[string]any{"service_id": "web"}}
			if scenario == "mixed" && i != 1 {
				e.Operation = "cpu"
				e.Params = map[string]any{}
			}
			entries = append(entries, e)
		}
	}
	switch scenario {
	case "role":
		s.Agents["verifier"].RestrictedSSH.AllowedTargets = []string{"node-a", "node-b"}
	case "alias":
		inv.Targets[2].Port = inv.Targets[0].Port
	case "duplicate":
		entries[2].Target = entries[0].Target
	case "cap":
		p.MaxTargets = 2
	case "default":
		p.MaxTargets = 0
	case "unauthorized":
		p.AllowedTargets = p.AllowedTargets[:2]
	case "environment":
		inv.Targets[2].Environment = "other"
	case "operation":
		inv.Targets[2].AllowedOperations = []string{"service_status"}
	case "parameter":
		entries[2].Params["service_id"] = "other"
	}
	raw, err := yaml.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.InventoryPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	c := sshDiagnosticCoordinator(t, s, p)
	input, _ := json.Marshal(entries)
	c.SetRunInputAssignments([]RunInputAssignment{{Name: "batch", Source: RunInputSourceFile, RawValue: input}})
	c.initialPrompt = "Follow the supplied batch"
	return c, p, hosts, tr
}

func beginBatch(t *testing.T, c *Coordinator) (context.Context, func()) {
	t.Helper()
	ctx, end := c.beginInvocationExecutionRun(t.Context())
	if err := c.AdmitExecutionPolicy(); err != nil {
		end()
		t.Fatal(err)
	}
	if err := c.resolveRunInputsForInvocation(ctx, c.initialPrompt); err != nil {
		end()
		t.Fatal(err)
	}
	if err := c.phaseWorkflow.Start(); err != nil {
		end()
		t.Fatal(err)
	}
	return ctx, end
}

func TestSSHBatchAdmission(t *testing.T) {
	for _, scenario := range []string{"role", "alias", "duplicate", "cap", "default", "unauthorized", "environment", "operation", "parameter", "decline", "skip"} {
		t.Run(scenario, func(t *testing.T) {
			c, _, hosts, _ := batchFixture(t, scenario)
			ctx, end := beginBatch(t, c)
			defer end()
			prompts := 0
			tools.SetOnAskUserTUI(func(context.Context, string, string, []tools.AskUserTUIOption, bool) (string, bool) {
				prompts++
				if scenario == "skip" {
					return `{"answers":["approve"]}`, true
				}
				return `{"answers":["reject"]}`, true
			})
			t.Cleanup(func() { tools.SetOnAskUserTUI(nil) })
			task := changeTask("scope-resolver", "scope")
			if scenario == "skip" {
				runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
				task = changeTask("inspector", "baseline-2")
			}
			_, err := c.ExecuteTasks(ctx, []TaskDef{task})
			if err == nil || (prompts == 1) != (scenario == "decline" || scenario == "skip") {
				t.Fatalf("scope %v prompts=%d", err, prompts)
			}
			for _, h := range hosts {
				if h.connections.Load() != 0 {
					t.Errorf("unexpected connection: %v", h.calls())
				}
			}
		})
	}
}

func batchDispatch(t *testing.T, ctx context.Context, c *Coordinator, i int) error {
	t.Helper()
	suffix := fmt.Sprintf("-%d", i)
	base := runDiagnosticTask(t, ctx, c, "inspector", "baseline"+suffix)
	plan, err := submitChange(t, ctx, c, changeTask("planner", "plan"+suffix, base.ID), changePlan, "instance-0")
	if err != nil {
		t.Fatal(err)
	}
	_, err = submitChange(t, ctx, c, changeTask("safety-reviewer", "review"+suffix, plan.ID), `{"decision":"allow","reason":"checked"}`, "Brief outage")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ExecuteTasks(ctx, []TaskDef{changeTask("executor", "dispatch"+suffix)})
	return err
}
func batchRestart(t *testing.T, ctx context.Context, c *Coordinator, i int) error {
	t.Helper()
	if err := batchDispatch(t, ctx, c, i); err != nil {
		return err
	}
	_, err := c.ExecuteTasks(ctx, []TaskDef{changeTask("verifier", fmt.Sprintf("check-%d", i))})
	return err
}

func TestSSHBatchWorkflow(t *testing.T) {
	for _, scenario := range []string{"approved", "mixed", "resume", "unhealthy", "reject", "cancel", "lost", "revoked"} {
		t.Run(scenario, func(t *testing.T) {
			c, policy, hosts, trace := batchFixture(t, scenario)
			ctx, end := beginBatch(t, c)
			defer func() {
				if end != nil {
					end()
				}
			}()
			prompts := 0
			tools.SetOnAskUserTUI(func(_ context.Context, q, _ string, opts []tools.AskUserTUIOption, free bool) (string, bool) {
				prompts++
				if free || opts[0].Value != "reject" {
					t.Fatal("unsafe confirmation")
				}
				if strings.Contains(q, "Confirm ordered") {
					if !strings.Contains(q, "Stop") || !strings.Contains(q, "node-c") || strings.Index(q, "node-b") < strings.Index(q, "node-a") {
						t.Errorf("preview %s", q)
					}
				} else {
					if !strings.Contains(q, c.RunInputSnapshot().ID) || !strings.Contains(q, "Brief outage") {
						t.Errorf("approval %s", q)
					}
					if strings.Contains(q, "node-b") {
						if scenario == "revoked" {
							c.restrictedSSH.OperatorPolicy.AllowedTargets = []string{"node-a", "node-b"}
						}
						if scenario == "reject" {
							return `{"answers":["reject"]}`, true
						}
						if scenario == "cancel" {
							return `{"cancelled":true}`, true
						}
					}
				}
				return `{"answers":["approve"]}`, true
			})
			t.Cleanup(func() { tools.SetOnAskUserTUI(nil) })
			runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
			var failed error
			for i := range 3 {
				if i == 1 && scenario == "resume" {
					end()
					end = nil
					c, ctx = restartDiagnostic(t, c, policy)
					if err := c.reconcileSSHIntent(ctx); err != nil {
						t.Fatal(err)
					}
					if prompts != 3 {
						t.Fatalf("missing resume confirmation: %d", prompts)
					}
				}
				if scenario == "mixed" && i != 1 {
					runDiagnosticTask(t, ctx, c, "inspector", fmt.Sprintf("baseline-%d", i+1))
					continue
				}
				if failed = batchRestart(t, ctx, c, i+1); failed != nil {
					break
				}
			}
			success := scenario == "approved" || scenario == "mixed" || scenario == "resume"
			if success != (failed == nil) {
				t.Fatalf("batch execution: %v", failed)
			}
			if success {
				runDiagnosticTask(t, ctx, c, "scope-resolver", "complete")
				runDiagnosticTask(t, ctx, c, "scope-resolver", "report")
				finish, err := (&finishTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Input: `{"response":"finished"}`})
				if err != nil || finish.IsError {
					t.Fatalf("finish %v %.600s", err, finish.Content)
				}
			} else {
				c.finalizePublicInvocationFailure(failed)
			}
			result := c.LastRunResult()
			if result == nil || result.GoalSatisfied != success {
				t.Fatalf("unexpected outcome: %+v, %s", result.Acceptance, result.Reason)
			}
			var report sshBatchReport
			if json.Unmarshal([]byte(result.Response), &report) != nil || len(report.Hosts) != 3 {
				t.Fatalf("report %.600s", result.Response)
			}
			replay, err := LoadCanonicalRunFinishedSnapshot(c.session.Workspace, result.RunID)
			if err != nil || replay == nil || replay.Response != result.Response {
				t.Fatalf("replay: %v %s", err, result.Response)
			}
			if !success && scenario != "lost" && report.Totals["failed"] != 1 {
				t.Fatalf("failed position missing: %s", result.Response)
			}
			if (scenario == "reject" && !strings.Contains(report.Stop, "rejected")) || (scenario == "cancel" && !strings.Contains(report.Stop, "cancelled")) {
				t.Fatalf("wrong stop cause: %q", report.Stop)
			}
			t.Log(result.Response)
			var order []string
			for i, h := range hosts {
				var calls, changes int
				if i < 3 && (i == 0 || success || i == 1 && scenario != "unhealthy") {
					calls, changes = 4, 1
					if scenario == "mixed" && i != 1 || i == 1 && (scenario == "reject" || scenario == "cancel" || scenario == "revoked") {
						calls, changes = 1, 0
					}
				}
				if int(h.restarts.Load()) != changes || int(h.connections.Load()) != calls || h.other.Load() != 0 {
					t.Errorf("host %d calls %v connections %d changes %d", i, h.calls(), h.connections.Load(), h.restarts.Load())
				}
				for range calls {
					order = append(order, fmt.Sprintf("node-%c", 'a'+i))
				}
			}
			trace.mu.Lock()
			defer trace.mu.Unlock()
			if trace.peak != 1 || !slices.Equal(trace.order, order) {
				t.Fatalf("peak=%d order=%v", trace.peak, trace.order)
			}
			if success && report.Totals["success"] != 3 || !success && (report.Stop == "" || report.Hosts[2].Status != "not_started") || scenario == "lost" && report.Hosts[1].Status != "unknown" {
				t.Fatalf("progress %s", result.Response)
			}
		})
	}
}

// An operator can stop between hosts by declining the next step. The skipped
// host never connected, so the report must not call it a failed operation.
func TestSSHBatchDeclinedStepNotStarted(t *testing.T) {
	c, _, hosts, _ := batchFixture(t, "mixed")
	ctx, end := beginBatch(t, c)
	defer end()
	tools.SetOnAskUserTUI(func(context.Context, string, string, []tools.AskUserTUIOption, bool) (string, bool) {
		return `{"answers":["approve"]}`, true
	})
	t.Cleanup(func() { tools.SetOnAskUserTUI(nil) })
	runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
	runDiagnosticTask(t, ctx, c, "inspector", "baseline-1")
	c.SetStepConfirmFn(func(context.Context, []TaskDef) (bool, error) { return false, nil })
	_, err := c.ExecuteTasks(ctx, []TaskDef{changeTask("inspector", "baseline-2")})
	if err == nil {
		t.Fatal("declined step ran")
	}
	c.finalizePublicInvocationFailure(err)
	var report sshBatchReport
	if err := json.Unmarshal([]byte(c.LastRunResult().Response), &report); err != nil {
		t.Fatal(err)
	}
	if hosts[0].connections.Load() != 1 || hosts[1].connections.Load()+hosts[2].connections.Load() != 0 {
		t.Fatalf("unexpected connections: %v %v %v", hosts[0].calls(), hosts[1].calls(), hosts[2].calls())
	}
	if len(report.Hosts) != 3 || report.Hosts[1].Status != "not_started" || report.Hosts[1].Attempt != 0 || report.Totals["success"] != 1 || report.Totals["not_started"] != 2 || !strings.Contains(report.Stop, "user declined") {
		t.Fatalf("progress %+v", report)
	}
}

func TestSSHBatchReconcilePending(t *testing.T) {
	c, policy, hosts, _ := batchFixture(t, "lost")
	ctx, end := beginBatch(t, c)
	defer func() {
		if end != nil {
			end()
		}
	}()
	approvals := 0
	tools.SetOnAskUserTUI(func(context.Context, string, string, []tools.AskUserTUIOption, bool) (string, bool) {
		approvals++
		return `{"answers":["approve"]}`, true
	})
	t.Cleanup(func() { tools.SetOnAskUserTUI(nil) })
	runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
	if err := batchRestart(t, ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	if err := batchDispatch(t, ctx, c, 2); err != nil {
		t.Fatal(err)
	}
	interrupted := &RunResult{RunInputs: c.RunInputSnapshot(), StopReason: StopReasonCancelled}
	c.projectSSHBatch(ctx, interrupted)
	var progress sshBatchReport
	if json.Unmarshal([]byte(interrupted.Response), &progress) != nil || progress.Stop != "cancelled" || progress.Totals["unknown"] != 1 {
		t.Fatalf("interrupted dispatch: %s", interrupted.Response)
	}
	end()
	end = nil
	c, ctx = restartDiagnostic(t, c, policy)
	snap := c.RunInputSnapshot()
	b, _, err := c.acceptedSSHBatch(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	// The two services deliberately share the same instance generation.
	raw, a, _, err := c.resolveVerifiedRuntimeOutput(ctx, FactRef{TaskID: b.Stages[0].Dispatch}, "dispatch")
	if err != nil {
		t.Fatal(err)
	}
	var receipt sshDispatch
	data, _ := json.Marshal(raw)
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	x := sshChangeAttempt{task: taskDefFromTodoItem(a), sshChange: b.change(0)}
	if err := c.verifySSHBatchIntent(ctx, x, a, receipt); err != nil {
		t.Fatal(err)
	}
	x.sshChange = b.change(1)
	if c.verifySSHBatchIntent(ctx, x, a, receipt) == nil {
		t.Fatal("accepted another host's receipt")
	}
	reversed := slices.Clone(b.Entries)
	slices.Reverse(reversed)
	value, _ := json.Marshal(reversed)
	c.SetRunInputAssignments([]RunInputAssignment{{Name: "batch", Source: RunInputSourceFile, RawValue: value}})
	if err := c.resolveRunInputsForInvocation(WithSessionResume(ctx), ""); err == nil || !strings.Contains(err.Error(), "resume_input_conflict") {
		t.Fatalf("changed order: %v", err)
	}
	c.SetRunInputAssignments(nil)
	path := policy.Credentials["observer-key"]
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newPath, _ := diagnosticClient(t)
	replacement, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcileSSHIntent(ctx); err == nil {
		t.Fatal("accepted a replaced credential")
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	allowed := c.restrictedSSH.OperatorPolicy.AllowedTargets
	c.restrictedSSH.OperatorPolicy.AllowedTargets = allowed[:2]
	if err := c.reconcileSSHIntent(ctx); err == nil {
		t.Fatal("accepted revocation")
	}
	c.restrictedSSH.OperatorPolicy.AllowedTargets = allowed
	if hosts[1].connections.Load() != 3 {
		t.Fatalf("premature reconciliation: %v", hosts[1].calls())
	}
	err = c.reconcileSSHIntent(ctx)
	if err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("lost reply: %v", err)
	}
	c.finalizePublicInvocationFailure(err)
	progress = sshBatchReport{}
	if json.Unmarshal([]byte(c.LastRunResult().Response), &progress) != nil || progress.Totals["success"] != 1 || progress.Totals["unknown"] != 1 || !strings.Contains(progress.Stop, "prior instance") {
		t.Fatalf("refused resume lost its cause: %+v", progress)
	}
	if approvals != 3 || hosts[0].connections.Load() != 4 || hosts[0].restarts.Load() != 1 || hosts[1].restarts.Load() != 1 || !slices.Equal(hosts[1].calls(), []string{"node-b/service_status", "node-b/service_status", "node-b/restart_service", "node-b/service_status"}) || hosts[2].connections.Load()+hosts[3].connections.Load() != 0 {
		t.Fatalf("replayed or skipped an uncertain change: %v %v approvals %d", hosts[0].calls(), hosts[1].calls(), approvals)
	}
}

func TestSSHBatchContracts(t *testing.T) {
	result, err := LintTeam(sshBatchTeam, nil, nil, DefaultProviderRegistry)
	if err != nil || !result.Complete {
		t.Fatalf("static admission: %v %+v", err, result.Findings)
	}
	for _, finding := range result.Findings {
		if finding.Severity == "error" {
			t.Errorf("contract: %+v", finding)
		}
	}
}
