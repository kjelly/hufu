package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

func (h *diagnosticHost) serviceGuard(op string, params map[string]any) (string, uint32) {
	if params["service_id"] != "web" {
		h.other.Add(1)
		return "wrong service", 1
	}
	count := h.restarts.Load()
	running := h.stall != "stopped"
	id := fmt.Sprintf("instance-%d", count)
	healthy := h.stall != "unhealthy" || count == 0
	if op == "service_status" {
		if h.stall == "drift" && len(h.calls()) > 1 {
			id = "replacement"
		}
		if h.stall == "unchanged" {
			id = "instance-0"
		}
		return fmt.Sprintf(`{"instance_id":"%s","running":%t,"healthy":%t}`, id, running, healthy), 0
	}
	if op != "restart_service" || !running || params["expected_instance_id"] != id || params["expected_healthy"] != healthy {
		return "condition failed", 1
	}
	h.restarts.Add(1)
	if h.stall == "lost" {
		return "", 255
	}
	return "ok", 0
}

func changeTask(agent, id string, evidence ...string) TaskDef {
	return TaskDef{Agent: agent, ContractID: id, Goal: id, EvidenceFrom: evidence}
}

func submitChange(t *testing.T, ctx context.Context, c *Coordinator, task TaskDef, payload, expected string) (*TodoItem, error) {
	t.Helper()
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if (task.ContractID == "plan" || task.ContractID == "review") && !strings.Contains(call.Prompt, "Restart web on node-a") {
			return nil, fmt.Errorf("missing original request")
		}
		if !strings.Contains(call.Prompt, expected) {
			return nil, fmt.Errorf("missing %s evidence in %.800s", expected, call.Prompt)
		}
		id, _ := ctx.Value(todoIDKey{}).(string)
		tool := c.gatePolicyTools([]fantasy.AgentTool{&submitResultTool{coordinator: c, todoID: id}})[0]
		step, err := runScriptedCall(ctx, call, tool, task.ContractID, `{"status":"success","summary":"reviewed evidence","structured_payload":`+payload+`}`)
		if len(step.Response.Content) > 1 {
			if failure, ok := step.Response.Content[1].(fantasy.ToolResultContent).Result.(fantasy.ToolResultOutputContentError); ok {
				return nil, fmt.Errorf("submission refused: %w", failure.Error)
			}
		}
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{step}}, err
	}})
	out, err := c.ExecuteTasks(ctx, []TaskDef{task})
	if err != nil {
		return nil, fmt.Errorf("%s: %w %.500s", task.ContractID, err, out)
	}
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID == task.ContractID && item.Status == TaskDone {
			return item, nil
		}
	}
	return nil, fmt.Errorf("missing %s: %.500s", task.ContractID, out)
}

const changeRequest = `{"target_id":"node-a","operation_id":"restart_service","service_id":"web"}`
const changePlan = `{"impact":"Brief outage","preconditions":"running","stop_conditions":"drift","failure_action":"investigate manually","verification_seconds":120}`

func loadChangeTeam(t *testing.T, workspace, subject string) *TeamSession {
	t.Helper()
	s, err := LoadTeam("../../.agent-teams/ssh-ops-change", nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	s.Workspace = workspace
	if err := s.SetCompatibilityWorkspaceScope(subject); err != nil {
		t.Fatal(err)
	}
	s.Config.WorkerModel = "ollama/fixture"
	s.Config.CoordinatorModel = "ollama/fixture"

	return s
}

func TestSSHChangeWorkflow(t *testing.T) {
	for _, scenario := range []string{"approved", "timeout", "preview", "deny", "uncertain", "missing", "reject", "expired", "stopped", "drift", "lost", "unhealthy", "unchanged", "override"} {
		t.Run(scenario, func(t *testing.T) {
			s := loadChangeTeam(t, t.TempDir(), t.TempDir())
			policy, a, b := sshFixtureInventory(t, "ssh-ops-change", scenario, false)
			c := sshDiagnosticCoordinator(t, s, policy)
			c.initialPrompt = "Restart web on node-a"
			c.SetSemanticRunInputResolver(&recordingSemanticRunInputResolver{value: json.RawMessage(changeRequest)})
			if scenario != "preview" {
				c.SetRunInputAssignments([]RunInputAssignment{{Name: "target", Source: RunInputSourceCLI, RawValue: json.RawMessage(`"node-a"`)}, {Name: "mode", Source: RunInputSourceCLI, RawValue: json.RawMessage(`"apply"`)}})
			}
			prompts := 0
			tools.SetOnAskUserTUI(func(_ context.Context, q, kind string, options []tools.AskUserTUIOption, any bool) (string, bool) {
				prompts++
				for _, want := range []string{"node-a", "lab", "web", "restart_service", "instance-0", "Brief outage", "rollback", "verification_seconds"} {
					if !strings.Contains(q, want) {
						t.Errorf("missing %q in %s", want, q)
					}
				}
				if kind != "single_choice" || any || len(options) != 2 || options[0].Value != "reject" {
					t.Error("unsafe prompt")
				}
				switch scenario {
				case "missing":
					return "", false
				case "reject":
					return `{"answers":["reject"]}`, true
				case "expired":
					c.restrictedSSH.Now = func() time.Time { return time.Now().Add(time.Hour) }
				}
				return `{"answers":["approve"]}`, true
			})
			t.Cleanup(func() { tools.SetOnAskUserTUI(nil) })
			want := int32(0)
			defer func() {
				if b.connections.Load() != 0 || b.restarts.Load() != 0 || a.other.Load() != 0 || a.restarts.Load() != want || a.connections.Load() != int32(len(a.calls())) {
					t.Errorf("unexpected mutations %d, calls A %v, B %v", a.restarts.Load(), a.calls(), b.calls())
				}
			}()
			ctx, end := c.beginInvocationExecutionRun(t.Context())
			defer func() {
				if end != nil {
					end()
				}
			}()
			if err := c.AdmitExecutionPolicy(); err != nil {
				t.Fatal(err)
			}
			if err := c.resolveRunInputsForInvocation(ctx, "Restart web on node-a"); err != nil {
				t.Fatal(err)
			}
			if err := c.phaseWorkflow.Start(); err != nil {
				t.Fatal(err)
			}
			runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
			if scenario == "stopped" {
				if _, err := c.ExecuteTasks(ctx, []TaskDef{changeTask("inspector", "baseline")}); err == nil || !strings.Contains(err.Error(), "stopped") {
					t.Fatalf("stopped: %v", err)
				}
				return
			}
			baseline := runDiagnosticTask(t, ctx, c, "inspector", "baseline")
			proposal := changePlan
			if scenario == "timeout" {
				proposal = strings.Replace(changePlan, "120", "1", 1)
			}
			plan, err := submitChange(t, ctx, c, changeTask("planner", "plan", baseline.ID), proposal, "instance-0")
			if err != nil {
				t.Fatal(err)
			}
			decision := "allow"
			if scenario == "deny" || scenario == "uncertain" {
				decision = scenario
			}
			_, err = submitChange(t, ctx, c, changeTask("safety-reviewer", "review", plan.ID), `{"decision":"`+decision+`","reason":"checked target and necessity"}`, "Brief outage")
			if decision != "allow" {
				if err == nil || prompts != 0 || c.phaseWorkflow.State() != PhaseFailed {
					t.Fatalf("review did not stop: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.ExecuteTasks(ctx, []TaskDef{changeTask("executor", "dispatch"), changeTask("verifier", "check")})
			if slices.Contains([]string{"preview", "reject", "expired", "missing", "drift"}, scenario) {
				wantReason := map[string]string{"preview": "preview only", "reject": "explicit human approval", "missing": "explicit human approval", "drift": "baseline changed", "expired": "expired"}
				if err == nil || !strings.Contains(err.Error(), wantReason[scenario]) || (scenario == "preview") != (prompts == 0) {
					t.Fatalf("invalid refusal %v %.500s prompts=%d", err, out, prompts)
				}
				return
			}
			want = 1
			if prompts != 1 {
				t.Fatalf("dispatch: %v %.500s prompts=%d", err, out, prompts)
			}

			if !slices.Equal(a.calls(), []string{"node-a/service_status", "node-a/service_status", "node-a/restart_service", "node-a/service_status"}) {
				t.Fatalf("calls %v %v", a.calls(), err)
			}
			if scenario == "timeout" || scenario == "lost" || scenario == "unhealthy" || scenario == "unchanged" {
				wantReason := map[string]string{"timeout": "outcome_unknown", "lost": "outcome_unknown", "unchanged": "verification failed", "unhealthy": "healthy=false"}
				if err == nil || !strings.Contains(err.Error(), wantReason[scenario]) || c.phaseWorkflow.State() != PhaseFailed {
					t.Fatalf("wrong verification result %v %.500s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "approved" {
				end()
				end = nil
				c, ctx = restartDiagnostic(t, c, policy)
			}
			var check string
			for _, item := range c.taskTracker.TodoList().Items() {
				if item.ContractID == "check" {
					check = item.ID
				}
			}
			report := `{"assessment":"new instance verified"}`
			if scenario == "override" {
				report = `{"assessment":"false","outcome":{}}`
			}
			item, err := submitChange(t, ctx, c, changeTask("reporter", "report", check), report, "instance-1")
			if scenario == "override" {
				if err == nil || !strings.Contains(err.Error(), "outcome") {
					t.Fatalf("override %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			finish, err := (&finishTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Input: `{"response":"completed"}`})
			if err != nil || finish.IsError || c.LastRunResult() == nil || !c.LastRunResult().GoalSatisfied {
				t.Fatalf("finish: %v %.500s", err, finish.Content)
			}
			rendered, ok, err := RenderAcceptedResultReport(s.Dir, item.TypedResult)
			if err != nil || !ok || !strings.Contains(rendered, "instance-0 changed to instance-1") || c.phaseWorkflow.State() != PhaseDone {
				t.Fatalf("report %s %v", rendered, err)
			}
		})
	}
}

func TestSSHChangeIntentRace(t *testing.T) {
	dir := t.TempDir()
	var wins atomic.Int32
	var wg sync.WaitGroup
	x := sshChangeAttempt{id: "task", attempt: 1, task: TaskDef{RunInputSnapshotID: "snapshot"}}
	for range 2 {
		store, err := NewEventStore(dir, "run", "session")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		wg.Go(func() {
			if _, err := consumeSSHIntent(t.Context(), store, x, sshIntent{Kind: "ssh_change_intent"}); err == nil {
				wins.Add(1)
			} else if !strings.Contains(err.Error(), "already consumed") {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("intent committed %d times", wins.Load())
	}
}

func TestSSHChangeInterruption(t *testing.T) {
	if stage := os.Getenv("HUFU_TEST_CHANGE_CRASH"); stage != "" {
		runInterruptedChange(t, stage)
		return
	}
	for _, stage := range []string{"before", "after"} {
		t.Run(stage, func(t *testing.T) {
			policy, a, b := sshFixtureInventory(t, "ssh-ops-change", "", false)
			s := loadChangeTeam(t, t.TempDir(), t.TempDir())
			raw, err := json.Marshal(policy)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSSHChangeInterruption$")
			cmd.Env = append(os.Environ(), "HUFU_TEST_CHANGE_CRASH="+stage, "HUFU_TEST_CHANGE_WORK="+s.Workspace, "HUFU_TEST_CHANGE_SUBJECT="+s.Scope.SubjectRoot, "HUFU_TEST_CHANGE_POLICY="+string(raw), "TMPDIR="+t.TempDir())
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 42 {
				t.Fatalf("crash not reached %v %.1000s", err, output)
			}
			source, err := ReadResumeSource(s.Workspace, "", "")
			if err != nil {
				t.Fatal(err)
			}
			c := sshDiagnosticCoordinator(t, s, policy)
			if err := c.AuthorizeSessionRestore(source); err != nil {
				t.Fatal(err)
			}
			c.SetSessionData(source.Session)
			ctx, end := c.beginInvocationExecutionRun(t.Context())
			defer end()
			if err := c.AdmitExecutionPolicy(); err != nil {
				t.Fatal(err)
			}
			if err := c.selectRecoveryRunInputSnapshot(c.RunInputSnapshot()); err != nil {
				t.Fatal(err)
			}
			count := int32(0)
			if stage == "after" {
				count = 1
			}
			calls := len(a.calls())
			err = c.reconcileSSHIntent(ctx)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("now \"instance-%d\"", count)) || !strings.Contains(err.Error(), "unknown") {
				t.Fatalf("reconciliation %v phase %v", err, c.phaseWorkflow.State())
			}
			if len(a.calls()) != calls+1 || a.calls()[calls] != "node-a/service_status" || a.restarts.Load() != count || b.connections.Load() != 0 {
				t.Fatalf("calls %v %v", a.calls(), b.calls())
			}
			events, err := c.readActiveLineageEvents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var intents int
			for _, e := range events {
				if e.IdempotencyKey == sshIntentKey(c.RunInputSnapshot().ID) {
					intents++
					var intent sshIntent
					if json.Unmarshal(e.Payload, &intent) != nil || intent.Approver != os.Geteuid() || intent.PlanHash == "" || intent.ReviewHash == "" || intent.HostHash == "" || intent.Policy == "" || intent.Before.Instance != "instance-0" || intent.Expires.IsZero() {
						t.Fatalf("missing intent binding %s", e.ID)
					}
					x := sshChangeAttempt{task: TaskDef{RunInputSnapshotID: c.RunInputSnapshot().ID}, id: "other-task", attempt: 2}
					if _, err := consumeSSHIntent(ctx, c.EventStore(), x, intent); err == nil {
						t.Fatal("replayed consumed intent")
					}
				}
			}
			if intents != 1 {
				t.Fatalf("got %d intents", intents)
			}
		})
	}
}

// Exit without coordinator teardown at the durable intent or remote receipt.
// All workspaces, credentials, and server processes belong to the parent.
func runInterruptedChange(t *testing.T, stage string) {
	var policy sshpolicy.OperatorPolicy
	if err := json.Unmarshal([]byte(os.Getenv("HUFU_TEST_CHANGE_POLICY")), &policy); err != nil {
		t.Fatal(err)
	}
	s := loadChangeTeam(t, os.Getenv("HUFU_TEST_CHANGE_WORK"), os.Getenv("HUFU_TEST_CHANGE_SUBJECT"))
	c := sshDiagnosticCoordinator(t, s, &policy)
	c.SetRunInputAssignments([]RunInputAssignment{{Name: "target", Source: RunInputSourceCLI, RawValue: json.RawMessage(`"node-a"`)}, {Name: "mode", Source: RunInputSourceCLI, RawValue: json.RawMessage(`"apply"`)}})
	c.initialPrompt = "Restart web on node-a"
	c.SetSemanticRunInputResolver(&recordingSemanticRunInputResolver{value: json.RawMessage(changeRequest)})
	ctx, end := c.beginInvocationExecutionRun(t.Context())
	defer end()
	if err := c.AdmitExecutionPolicy(); err != nil {
		t.Fatal(err)
	}
	if err := c.resolveRunInputsForInvocation(ctx, "Restart web on node-a"); err != nil {
		t.Fatal(err)
	}
	if err := c.phaseWorkflow.Start(); err != nil {
		t.Fatal(err)
	}
	runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
	base := runDiagnosticTask(t, ctx, c, "inspector", "baseline")
	plan, err := submitChange(t, ctx, c, changeTask("planner", "plan", base.ID), changePlan, "instance-0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := submitChange(t, ctx, c, changeTask("safety-reviewer", "review", plan.ID), `{"decision":"allow","reason":"necessary"}`, "Brief outage"); err != nil {
		t.Fatal(err)
	}
	tools.SetOnAskUserTUI(func(context.Context, string, string, []tools.AskUserTUIOption, bool) (string, bool) {
		return `{"answers":["approve"]}`, true
	})
	store := c.EventStore()
	if stage == "before" {
		key := sshIntentKey(c.RunInputSnapshot().ID)
		store.lock()
		store.commitHook = func() error {
			if store.cachedEvents[len(store.cachedEvents)-1].IdempotencyKey == key {
				os.Exit(42)
			}
			return nil
		}
		store.release()
	} else {
		c.restrictedSSH.Observer = func(rec sshpolicy.DecisionRecord) {
			if rec.OperationID == "restart_service" && rec.Outcome == sshpolicy.OutcomeExecutedSuccess {
				os.Exit(42)
			}
		}
	}
	_, err = c.ExecuteTasks(ctx, []TaskDef{changeTask("executor", "dispatch"), changeTask("verifier", "check")})
	t.Fatalf("expected fixture interruption: %v", err)
}

func TestSSHChangeProbeProtocol(t *testing.T) {
	const good = `{"instance_id":"a","running":true,"healthy":true}`
	for _, tc := range []struct {
		raw        string
		cut, valid bool
	}{
		{good, false, true},
		{good + "\nSTDERR:\n" + good, false, false},
		{good, true, false},
		{good + "\n" + good, false, false},
		{`{"instance_id":"a","running":true}`, false, false},
		{`{"instance_id":"a","running":true,"healthy":false,"healthy":true}`, false, false},
		{`{"instance_id":"a","running":true,"healthy":null}`, false, false},
	} {
		if err := decodeSSHState(tc.raw, tc.cut, map[string]any{}); (err == nil) != tc.valid {
			t.Errorf("status %q truncated=%t: %v", tc.raw, tc.cut, err)
		}
	}
}
