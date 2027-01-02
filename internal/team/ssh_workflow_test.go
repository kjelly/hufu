package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
)

const diagnosticRequest = `{"target_id":"node-a","checks":["cpu","memory","disk","service_status","recent_logs"],"service_id":"web","log_id":"app","lines":10}`

func loadDiagnosticTeam(t *testing.T) *TeamSession {
	t.Helper()
	s, err := LoadTeam("../../.agent-teams/ssh-ops", nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	s.Workspace = t.TempDir()
	if err := s.SetCompatibilityWorkspaceScope(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s.Config.WorkerModel = "ollama/fixture"
	s.Config.CoordinatorModel = "ollama/fixture"
	return s
}

func sshDiagnosticCoordinator(t *testing.T, s *TeamSession, policy *sshpolicy.OperatorPolicy) *Coordinator {
	t.Helper()
	c, err := NewCoordinator(s, "", "", nil, nil, RoleModels{}, 1, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false, WithOperatorSSHPolicy(policy))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.SetSessionData(NewSession())
	c.SetRunInputAssignments([]RunInputAssignment{{Name: "target", Source: RunInputSourceCLI, RawValue: json.RawMessage(`"node-a"`)}})
	c.SetSemanticRunInputResolver(&recordingSemanticRunInputResolver{value: json.RawMessage(diagnosticRequest)})
	return c
}

func TestSSHDiagnosticWorkflow(t *testing.T) {
	s := loadDiagnosticTeam(t)
	policy, a, b := diagnosticInventory(t, "", false)
	c := sshDiagnosticCoordinator(t, s, policy)
	for _, tool := range agentToolNames(c.buildOrchestratorTools()) {
		if !slices.Contains([]string{"ask_user", "agent", "finish"}, tool) {
			t.Errorf("unexpected coordinator grant %s", tool)
		}
	}
	for _, name := range []string{"scope-resolver", "inspector", "verifier", "helper"} {
		for _, tool := range agentToolNames(c.selectWorkerTools(s.Agents[name])) {
			if tool != "submit_result" && !(tool == "ssh" && name == "inspector") {
				t.Errorf("%s has unexpected %s grant", name, tool)
			}
		}
	}
	ctx, end := c.beginInvocationExecutionRun(t.Context())
	defer func() {
		if end != nil {
			end()
		}
	}()
	if err := c.AdmitExecutionPolicy(); err != nil {
		t.Fatal(err)
	}
	if err := c.resolveRunInputsForInvocation(ctx, "Check node-a"); err != nil {
		t.Fatal(err)
	}
	if err := c.phaseWorkflow.Start(); err != nil {
		t.Fatal(err)
	}
	runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
	if names := agentToolNames(c.selectWorkerToolsForTask(s.Agents["inspector"], diagnosticTasks()[0])); !slices.Equal(names, []string{"ssh"}) {
		t.Fatalf("inspector grants: %v", names)
	}
	out, err := c.ExecuteTasks(ctx, diagnosticTasks())
	if err != nil {
		t.Fatalf("read: %v %s", err, out)
	}
	if !slices.Equal(a.calls(), []string{"node-a/cpu", "node-a/memory", "node-a/disk", "node-a/service_status", "node-a/recent_logs"}) || a.connections.Load() != 5 || b.connections.Load() != 0 || len(b.calls()) > 0 || a.state != "inactive" || b.state != "inactive" {
		t.Fatalf("calls A %v B %v, connections %d %d", a.calls(), b.calls(), a.connections.Load(), b.connections.Load())
	}
	receipts := checkDiagnosticReplay(t, ctx, c)
	end()
	end = nil
	next, recovered := restartDiagnostic(t, c, policy)
	verifyDiagnosticReport(t, recovered, next, false)
	if !sameCanonicalEvidence(receipts, diagnosticReadReceipts(t, recovered, next)) {
		t.Fatal("read receipt hashes or originating events changed across restart")
	}
	finish, err := (&finishTool{coordinator: next}).Run(recovered, fantasy.ToolCall{Input: `{"response":"All healthy"}`})
	if err != nil || finish.IsError {
		t.Fatalf("finish: %v %.400s", err, finish.Content)
	}
	result := next.LastRunResult()
	if result == nil || !result.GoalSatisfied || result.Outcome != RunOutcomeCompleted {
		t.Fatalf("unexpected outcome %.300v", result)
	}
	var replay string
	for _, item := range next.taskTracker.TodoList().Items() {
		if item.ContractID == "report" {
			rendered, configured, err := RenderAcceptedResultReport("../../.agent-teams/ssh-ops", item.TypedResult)
			if err != nil || !configured {
				t.Fatalf("report replay: %v", err)
			}
			replay = rendered
		}
	}
	if !strings.Contains(replay, "node-a health is unhealthy") || strings.Count(replay, "receipt ") != 5 || !strings.Contains(replay, "truncated") || result.Response != replay {
		t.Fatalf("CLI report differs from replay: %.700s", result.Response)
	}
	wire, err := json.Marshal(result)
	var projected RunResult
	if err != nil || json.Unmarshal(wire, &projected) != nil || !projected.GoalSatisfied || projected.Response != replay || FormatCanonicalStatus(&projected) != FormatCanonicalStatus(result) || !strings.Contains(string(wire), "inactive") {
		t.Fatalf("CLI and JSON projection differ: %v %.400s", err, wire)
	}
	if a.connections.Load() != 5 || b.connections.Load() != 0 {
		t.Fatal("repeated reads on recovery")
	}
	inventory, err := os.ReadFile(policy.InventoryPath)
	if err != nil {
		t.Fatal(err)
	}
	drifted := strings.Replace(string(inventory), "fixture-1", "fixture-2", 1)
	if drifted == string(inventory) {
		t.Fatal("inventory version not found")
	}
	if err := os.WriteFile(policy.InventoryPath, []byte(drifted), 0600); err != nil {
		t.Fatal(err)
	}
	if err := next.selectRecoveryRunInputSnapshot(next.RunInputSnapshot()); err == nil {
		t.Fatal("accepted drifted inventory")
	}
}

func diagnosticTasks() []TaskDef {
	var tasks []TaskDef
	for _, op := range []string{"cpu", "memory", "disk", "service_status", "recent_logs"} {
		tasks = append(tasks, TaskDef{Agent: "inspector", ContractID: op, Goal: op})
	}
	return tasks
}

func TestSSHDiagnosticOverride(t *testing.T) {
	policy, a, b := diagnosticInventory(t, "", false)
	c := sshDiagnosticCoordinator(t, loadDiagnosticTeam(t), policy)
	c.SetSemanticRunInputResolver(&recordingSemanticRunInputResolver{value: json.RawMessage(`{"target_id":"node-a","checks":["service_status"],"service_id":"web"}`)})
	ctx, end := c.beginInvocationExecutionRun(t.Context())
	defer end()
	if err := c.AdmitExecutionPolicy(); err != nil {
		t.Fatal(err)
	}
	if err := c.resolveRunInputsForInvocation(ctx, "Check web on node-a"); err != nil {
		t.Fatal(err)
	}
	if err := c.phaseWorkflow.Start(); err != nil {
		t.Fatal(err)
	}
	runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
	if _, err := c.ExecuteTasks(ctx, diagnosticTasks()); err != nil {
		t.Fatal(err)
	}
	verifyDiagnosticReport(t, ctx, c, true)
	if !slices.Equal(a.calls(), []string{"node-a/service_status"}) || a.connections.Load() != 1 || b.connections.Load() != 0 {
		t.Fatalf("unexpected calls %v %v", a.calls(), b.calls())
	}
}

func verifyDiagnosticReport(t *testing.T, ctx context.Context, c *Coordinator, override bool) {
	rejected := false
	t.Helper()
	missing := newTestCoordinator(t)
	var evidence []string
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.Agent == "inspector" {
			evidence = append(evidence, item.ID)
		}
	}
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		prompt := call.Prompt
		if !strings.Contains(prompt, "inactive") || strings.Contains(prompt, "fixturesecret") || !strings.Contains(prompt, "untrusted remote data") {
			return nil, fmt.Errorf("invalid observation delivered to verifier %.800s", prompt)
		}
		id, _ := ctx.Value(todoIDKey{}).(string)
		tool := c.gatePolicyTools([]fantasy.AgentTool{&submitResultTool{coordinator: c, todoID: id}})[0]
		shape := tool.Info().Parameters["structured_payload"].(map[string]any)
		props, _ := shape["properties"].(map[string]any)
		if len(props) != 2 || props["health"] == nil || !strings.Contains(fmt.Sprint(props["assessment"]), "at most 2000 characters") {
			return nil, fmt.Errorf("unexpected verifier fields: %v", props)
		}
		if !override {
			if err := checkDiagnosticBindings(ctx, c, id, missing); err != nil {
				return nil, err
			}
		}
		report := `{"status":"success","summary":"Web service inactive","structured_payload":{"health":"unhealthy","assessment":"Web service inactive"}}`
		if override {
			cpu, err := c.resolveRuntimeOutputValue(ctx, FactRef{Name: "check", TaskID: "cpu"}, "observation")
			if err != nil {
				return nil, err
			}
			exact, err := json.Marshal(cpu)
			if err != nil {
				return nil, err
			}
			forged := strings.Replace(report, `"health":`, `"cpu":`+string(exact)+`,"health":`, 1)
			rejection, err := tool.Run(ctx, fantasy.ToolCall{ID: "override", Name: "submit_result", Input: forged})
			if err != nil || !rejection.IsError || !strings.Contains(rejection.Content, "cpu") {
				return nil, fmt.Errorf("invalid override response %v %.300s", err, rejection.Content)
			}
			rejected = true
			return nil, fmt.Errorf("fixture stopped after rejected receipt override")
		}
		step, err := runScriptedCall(ctx, call, tool, "report", report)
		if len(step.Response.Content) > 1 {
			outcome := step.Response.Content[1].(fantasy.ToolResultContent)
			if failure, ok := outcome.Result.(fantasy.ToolResultOutputContentError); ok {
				return nil, fmt.Errorf("report rejected: %w", failure.Error)
			}
		}
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{step}}, err
	}})
	out, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "verifier", ContractID: "report", Goal: "report", EvidenceFrom: evidence}})
	if override {
		if !rejected || err == nil || c.phaseWorkflow.State() == PhaseDone {
			t.Fatalf("override admission %.500v", err)
		}
		return
	}
	if err != nil || c.phaseWorkflow.State() != PhaseDone {
		t.Fatalf("report: %v, state=%s, %s", err, c.phaseWorkflow.State(), out)
	}
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID == "report" {
			payload := string(item.TypedResult.StructuredPayload.Value)
			if !strings.Contains(payload, "unhealthy") || !strings.Contains(payload, "node-b") || strings.Count(payload, "[REDACTED]") < 2 || strings.Contains(payload, "fixturesecret") || strings.Count(payload, "receipt_id") != 5 {
				t.Fatalf("unexpected report: %.1400s", payload)
			}
			return
		}
	}
	t.Fatal("missing report")
}

func runDiagnosticTask(t *testing.T, ctx context.Context, c *Coordinator, worker, id string) *TodoItem {
	t.Helper()
	out, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: worker, ContractID: id, Goal: id}})
	if err != nil {
		t.Fatalf("%s: %v (%s)", id, err, out)
	}
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID == id && item.Status == TaskDone {
			return item
		}
	}
	t.Fatalf("missing completion of %s: %s", id, out)
	return nil
}

func restartDiagnostic(t *testing.T, c *Coordinator, policy *sshpolicy.OperatorPolicy) (*Coordinator, context.Context) {
	t.Helper()
	session, profile, id := cloneSession(c.session, c.session.Workspace), c.ExecutionProfile(), c.executionRunID
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := ReadResumeSource(session.Workspace, "", id)
	if err != nil {
		t.Fatal(err)
	}
	next := sshDiagnosticCoordinator(t, session, policy)
	next.SetExecutionProfile(profile)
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

func diagnosticReadReceipts(t *testing.T, ctx context.Context, c *Coordinator) []StructuredStepEvidence {
	t.Helper()
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if strings.Contains(string(e.Payload), "fixturesecret") {
			t.Fatalf("secret in %s", e.Type)
		}
	}
	rows, err := LoadStructuredStepReceipts(ctx, c.artifactStoreRootPath(), events)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		r := row.Receipt
		if r.Tool != "ssh" || r.ID == "" || seen[r.ID] || r.ExitCode != 0 || r.StartedAt.IsZero() || r.FinishedAt.Before(r.StartedAt) || strings.Contains(r.Stdout, "fixturesecret") {
			t.Fatalf("invalid receipt %s %s", r.Tool, r.ID)
		}
		seen[r.ID] = true
	}
	if len(seen) != 5 {
		t.Fatalf("got %d receipts", len(seen))
	}
	return rows
}

func checkDiagnosticReplay(t *testing.T, ctx context.Context, c *Coordinator) []StructuredStepEvidence {
	t.Helper()
	rows := diagnosticReadReceipts(t, ctx, c)
	items := c.taskTracker.TodoList().Items()
	spec := VerificationSpec{Type: VerifyTaskOutputAssert, WorksetSourceTask: "recent_logs", TaskOutputName: "observation", Assertions: []JSONAssertion{{Pointer: "/truncated", Op: "exists"}}}
	if _, err := ReplayTaskOutputAssertions(items, c.executionRunID, c.RunInputSnapshot(), spec); err != nil {
		t.Fatal(err)
	}
	for i, item := range items {
		if item.ContractID == "recent_logs" {
			data, _ := json.Marshal(item.TypedResult.RuntimeOutputs)
			if !strings.Contains(string(data), `"truncated":true`) || !strings.Contains(string(data), "node-b") || strings.Count(string(data), "[REDACTED]") < 2 || strings.Contains(string(data), "fixturesecret") {
				t.Fatalf("invalid logs %.500s", data)
			}
			for _, fault := range []string{"missing", "stale", "cross-run"} {
				detached := cloneTodoItem(item)
				detached.ExecutionReceipts = nil
				switch fault {
				case "missing":
					detached.ExecutionReceipt = nil
				case "stale":
					detached.ExecutionReceipt.RunInputSnapshotHash = "stale"
				case "cross-run":
					detached.ExecutionReceipt.RunID = "other-run"
				}
				items[i] = detached
				if _, err := ReplayTaskOutputAssertions(items, c.executionRunID, c.RunInputSnapshot(), spec); err == nil {
					t.Fatalf("accepted %s log receipt", fault)
				}
			}
			items[i] = item
		}
	}
	return rows
}

func TestSSHDiagnosticRefusals(t *testing.T) {
	for _, tc := range []struct{ name, selection, candidate string }{
		{"missing", "", ""},
		{"multiple", "node-a", `{"target_id":["node-a","node-b"],"checks":["disk"]}`},
		{"mixed request", "node-a", "null"},
		{"explicit", "node-a", ""},
		{"command", "node-a", `{"target_id":"node-a","checks":["cpu"],"command":"extra"}`},
		{"alias", "alias", `{"target_id":"alias","checks":["cpu"]}`},
		{"unapproved", "node-b", `{"target_id":"node-b","checks":["cpu"]}`},
		{"unknown service", "node-a", strings.Replace(diagnosticRequest, "web", "other", 1)},
		{"direct", "node-a", ""},
		{"unattended", "node-a", ""},
		{"disabled", "node-a", ""},
		{"wrong key", "node-a", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, a, b := diagnosticInventory(t, "", tc.name == "wrong key")
			if tc.name == "disabled" {
				policy.Enabled = false
			}
			c := sshDiagnosticCoordinator(t, loadDiagnosticTeam(t), policy)
			if tc.selection == "" {
				c.SetRunInputAssignments(nil)
			} else {
				target, _ := json.Marshal(tc.selection)
				c.SetRunInputAssignments([]RunInputAssignment{{Name: "target", Source: RunInputSourceCLI, RawValue: target}})
			}
			if tc.name == "explicit" {
				c.SetRunInputAssignments([]RunInputAssignment{{Name: "target", Source: RunInputSourceCLI, RawValue: json.RawMessage(`"node-a"`)}, {Name: "request", Source: RunInputSourceCLI, RawValue: json.RawMessage(diagnosticRequest)}})
			}
			if tc.candidate != "" {
				c.SetSemanticRunInputResolver(&recordingSemanticRunInputResolver{value: json.RawMessage(tc.candidate)})
			}
			c.unattended = tc.name == "unattended"
			var err error
			if tc.name == "direct" {
				_, err = c.RunDirectAgent(t.Context(), "inspector", "read cpu")
			} else {
				ctx, end := c.beginInvocationExecutionRun(t.Context())
				defer end()
				err = c.AdmitExecutionPolicy()
				if err == nil {
					err = c.resolveRunInputsForInvocation(ctx, "Check node-a")
				}
				if err == nil {
					err = c.phaseWorkflow.Start()
				}
				if err == nil {
					_, err = c.ExecuteTasks(ctx, []TaskDef{{Agent: "scope-resolver", ContractID: "scope", Goal: "scope"}})
				}
				if err == nil {
					_, err = c.ExecuteTasks(ctx, diagnosticTasks())
				}
			}
			want := int32(0)
			if tc.name == "wrong key" {
				want = 1
			}
			if err == nil || a.connections.Load() != want || b.connections.Load() != 0 || len(a.calls())+len(b.calls()) != 0 {
				t.Fatalf("err %.400v connections %d %d ops %v %v", err, a.connections.Load(), b.connections.Load(), a.calls(), b.calls())
			}
			if tc.name == "wrong key" && !strings.Contains(err.Error(), string(sshpolicy.DenialHostKeyMismatch)) {
				t.Fatalf("missing denial category: %.400v", err)
			}
		})
	}
}

func TestSSHDiagnosticInterruptedRead(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel", "remote failure"} {
		t.Run(mode, func(t *testing.T) {
			stall := "memory"
			if mode == "remote failure" {
				stall = "fail"
			}
			policy, a, b := diagnosticInventory(t, stall, false)
			c := sshDiagnosticCoordinator(t, loadDiagnosticTeam(t), policy)
			ctx, end := c.beginInvocationExecutionRun(t.Context())
			defer end()
			if err := c.AdmitExecutionPolicy(); err != nil {
				t.Fatal(err)
			}
			if err := c.resolveRunInputsForInvocation(ctx, "check node-a"); err != nil {
				t.Fatal(err)
			}
			if err := c.phaseWorkflow.Start(); err != nil {
				t.Fatal(err)
			}
			runDiagnosticTask(t, ctx, c, "scope-resolver", "scope")
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			if mode == "cancel" {
				done := make(chan struct{})
				go func() {
					defer close(done)
					select {
					case <-a.ready:
						cancel()
					case <-ctx.Done():
					}
				}()
				defer func() { cancel(); <-done }()
			}
			_, err := c.ExecuteTasks(ctx, diagnosticTasks())
			if err == nil || !slices.Equal(a.calls(), []string{"node-a/cpu", "node-a/memory"}) || b.connections.Load() != 0 || c.phaseWorkflow.State() == PhaseDone {
				t.Fatalf("partial result %.400v calls %v", err, a.calls())
			}
			if mode == "timeout" || mode == "remote failure" {
				events, err := c.readActiveLineageEvents(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				rows, err := LoadStructuredStepReceipts(t.Context(), c.artifactStoreRootPath(), events)
				if err != nil || len(rows) != 2 {
					t.Fatalf("partial receipts: %d %v", len(rows), err)
				}
				r := rows[1].Receipt
				item := c.todoItemByID(r.TaskID)
				if r.StepID != "memory" || r.ExitCode == 0 || item.RuntimeError == nil {
					t.Fatalf("missing failed step %s: %d", r.StepID, r.ExitCode)
				}
				if mode == "timeout" && item.RuntimeError.Category != CategoryTimeout {
					t.Fatalf("timeout category: %v", item.RuntimeError.Category)
				}
				if mode == "remote failure" && (r.ExitCode != 7 || item.RuntimeError.ExitCode == nil || *item.RuntimeError.ExitCode != 7 || len(r.Stderr) > 64<<10 || strings.Count(r.Stderr, "\n") > 100+12 || !strings.Contains(r.Stderr, "[truncated]") || !strings.Contains(r.Stderr, "last line") || strings.Contains(r.Stderr, "fixturesecret98765")) {
					t.Fatalf("invalid failure evidence %d %.250s", r.ExitCode, r.Stderr)
				}
			}
			if _, err := c.resolveRuntimeOutputValue(t.Context(), FactRef{Name: "first", TaskID: "cpu"}, "observation"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRestrictedSSHReadPlan(t *testing.T) {
	path, key := writeSharedSSHInventory(t)
	inv, digest, err := sshpolicy.LoadInventoryFile(path)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := sshpolicy.ResolveSnapshot(inv, digest, path, sshpolicy.OperatorPolicy{Enabled: true, AllowedTargets: []string{"host-a"}, Credentials: map[string]string{"shared-key": key}}, sshpolicy.TeamPolicy{Enabled: true}, sshpolicy.RolePolicy{}, sshpolicy.ApprovedScope{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw     string
		allowed bool
	}{
		{`{"target_id":"host-a","operations":{"read_status":{"params":{},"max_lines":3}}}`, true},
		{`{"target_id":"host-b","operations":{"read_status":{"params":{},"max_lines":3}}}`, false},
		{`{"target_id":"host-a","operations":{"read_status":{"params":{"cmd":"other"},"max_lines":3}}}`, false},
		{`{"target_id":"host-a","operations":{"read_status":{"params":{},"max_lines":0}}}`, false},
	} {
		var plan sshReadPlan
		if err := json.Unmarshal([]byte(tc.raw), &plan); err != nil {
			t.Fatal(err)
		}
		if err := plan.validate(snapshot); (err == nil) != tc.allowed {
			t.Fatalf("plan %s: %v", tc.raw, err)
		}
	}
}

// Exercise both adapters after restart with the same verified CPU read.
// Keep the accepted receipts intact when simulating an unavailable source.
func checkDiagnosticBindings(ctx context.Context, c *Coordinator, id string, missing *Coordinator) error {
	report := c.todoItemByID(id)
	cpu, err := c.resolveRuntimeOutputValue(ctx, FactRef{Name: "check", TaskID: "cpu"}, "observation")
	if err != nil {
		return err
	}
	exact, err := json.Marshal(cpu)
	if err != nil {
		return err
	}
	const valid = `{"health":"unhealthy","assessment":"Web service inactive"}`
	masked := strings.Replace(valid, "Web service inactive", maskedReportText, 1)
	if err := compareSubmissionAdapters(ctx, c, report, masked, RepairFailureSource); err != nil {
		return err
	}
	for _, tc := range []struct {
		raw    string
		reason RepairFailureReason
	}{
		{valid, ""},
		{`{"health":"unknown-value","assessment":"Web service inactive"}`, RepairFailureInvalidSchema},
		{`{"health":"unhealthy","assessment":false,"cpu":` + string(exact) + "}", RepairFailureInvalidSchema},
		{strings.Replace(valid, "Web service inactive", strings.Repeat("界", 2001), 1), RepairFailureInvalidSchema},
		{`{"cpu":` + string(exact) + "," + valid[1:], RepairFailureInvalidSchema},
		{valid, RepairFailureSource},
	} {
		owner, item := c, report
		if tc.reason == RepairFailureSource {
			// Supply an empty source inventory to both adapters.
			owner = missing
			owner.session.ResultContracts = c.session.ResultContracts
			item = owner.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: item.Agent, ResultContract: item.ResultContract}})[0]
		}
		if err := compareSubmissionAdapters(ctx, owner, item, tc.raw, tc.reason); err != nil {
			return err
		}
	}
	return nil
}
