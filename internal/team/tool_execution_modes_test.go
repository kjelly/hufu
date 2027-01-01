package team

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/lineage"
	"github.com/kjelly/hufu/internal/mcp"
	"github.com/kjelly/hufu/internal/tools"
)

// Use the same frozen mode and workspace ledger across the adapters of one
// request. Log elapsed time only after checking the effects. Repeated runs
// sample whole fixtures, including their local setup, without timing gates.
func TestToolExecutionModes(t *testing.T) {
	for _, mode := range []string{"off", operationLogOnly, operationEnforce} {
		t.Run(mode, func(t *testing.T) {
			c := operationCoordinator(t, t.TempDir(), mode)
			var observations int
			c.SetStatusReporter(func(e StatusEvent) {
				if e.Type == "operation_policy" {
					observations++
					if e.Data["model_calls"] != 0 {
						t.Errorf("unexpected model call: %v", e.Data)
					}
				}
			})
			root := context.WithValue(t.Context(), tools.UnattendedKey, true)
			ctx, end, err := c.beginWorkflowInvocation(root, false)
			if err != nil {
				t.Fatal(err)
			}
			defer end()
			ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
			sample := func(route string, observesTool bool, check func(*testing.T, context.Context)) {
				t.Run(route, func(t *testing.T) {
					before := observations
					start := time.Now()
					check(t, ctx)
					elapsed := time.Since(start)
					monitored := mode != "off" && observesTool
					if (observations > before) != monitored {
						t.Fatalf("policy observations=%d, monitored=%t", observations-before, monitored)
					}
					t.Logf("sample %s %s %d", mode, route, elapsed.Nanoseconds())
				})
			}
			sample("worker", true, func(t *testing.T, ctx context.Context) {
				runToolExecution(t, ctx, "read", 1)
				runToolExecution(t, ctx, "write", 1)
			})
			// This executor replaces the manager before final MCP authorization.
			sample("gateway_grant", false, func(t *testing.T, ctx context.Context) {
				runToolExecution(t, ctx, "mcp", 1)
				runToolExecution(t, ctx, "ungranted", 1)
			})
			for _, path := range []string{"static", "gateway"} {
				sample(path, true, func(t *testing.T, ctx context.Context) {
					fake := newMCPActionFake(collectDebugTool("v1"))
					_, _, invoke := mcpWorkerInvocation(t, gateTestCoordinator(), fake, path)
					const payload = `{"service":"api"}`
					if !invoke(ctx, payload) || fake.calls.Load() != 1 {
						t.Fatal("allowed call did not reach the manager exactly once")
					}
					denied := false
					ctx = mcp.WithToolAuthorizer(ctx, func(context.Context, string, string, string) error {
						denied = true
						return os.ErrPermission
					})
					if invoke(ctx, payload) || !denied || fake.calls.Load() != 1 {
						t.Fatalf("denied=%t calls=%d", denied, fake.calls.Load())
					}
				})
			}
			sample("runtime_mcp", true, checkRuntimeMCPCalls)
			sample("agent_mcp", true, checkAgentMCPCalls)
			sample("declared", true, checkDeclaredWrites)
			sample("hook", true, checkReviewedWrites)
			sample("retry", true, func(t *testing.T, ctx context.Context) {
				checkDelegatedRetry(t, ctx, mode)
			})
			// These fixtures exercise provider boundaries without inspecting nested effects.
			sample("command", false, checkCommandActionEnvironment)
			sample("go", false, checkGoActionEnvironment)
			sample("resume", false, checkInterruptedCatalogActions)
			sample("backend", false, func(t *testing.T, ctx context.Context) {
				manager := newExternalCostManager(t, cost.PriceConfig{BillingMode: cost.BillingMetered, OpaqueMaxUSDPerInvocation: "0.75"}, cost.PolicyConfig{MaxRunUSD: "2"})
				provider := &externalCostTestProvider{name: "codex"}
				backend, _, store := newExternalCostBackend(t, manager, provider)
				_, err := runBackendAttempt(ctx, backend, externalCostAttempt())
				if mode == operationEnforce {
					if err == nil || !strings.Contains(err.Error(), "per-call tool authorization") || provider.calls != 0 || len(readCostEvents(t, store)) != 0 {
						t.Fatalf("unsupported backend: %v calls=%d", err, provider.calls)
					}
				} else if err != nil || provider.calls != 1 {
					t.Fatalf("backend: %v calls=%d", err, provider.calls)
				}
			})
			sample("upload", true, func(t *testing.T, ctx context.Context) {
				store, err := lineage.New(c.eventStore.store)
				if err != nil {
					t.Fatal(err)
				}
				checkRecordedUploads(t, ctx, store, mode)
			})
		})
	}
}

func checkRuntimeMCPCalls(t *testing.T, ctx context.Context) {
	fake := newMCPActionFake(collectDebugTool("v1"))
	c, _, _ := newMCPCatalogActionRuntime(t, fake, true)
	for _, deny := range []bool{false, true} {
		if deny {
			c.SetAuthorizationPolicy(denyMCPAuthorizationPolicy{})
		}
		task, item := addCatalogActionTodo(c, mcpCatalogActionTask(`{"service":"api"}`))
		_, err := c.executeRuntimeAction(ctx, task, item.ID)
		if (err != nil) != deny || deny && !strings.Contains(err.Error(), mcpActionAuthorizationDenied) || fake.calls.Load() != 1 {
			t.Fatalf("deny=%t error=%v calls=%d", deny, err, fake.calls.Load())
		}
	}
}

func checkAgentMCPCalls(t *testing.T, ctx context.Context) {
	marker := filepath.Join(t.TempDir(), "calls")
	t.Setenv("CALL_MARKER", marker)
	server := mcp.NewAgentMCPServer("worker", map[string]agent.MCPToolConfig{
		"probe": {Cmd: `printf x >> "$CALL_MARKER"`},
	}, "sh")
	tool := gateTestCoordinator().gatePolicyTools(server.RegisterTools("", "", ""))[0]
	ctx = tools.SetToolsAllowed(ctx, []string{"probe"})
	for _, deny := range []bool{false, true} {
		authorized := false
		callCtx := mcp.WithToolAuthorizer(ctx, func(context.Context, string, string, string) error {
			authorized = true
			if deny {
				return os.ErrPermission
			}
			return nil
		})
		resp, err := tool.Run(callCtx, fantasy.ToolCall{ID: "probe", Name: "probe", Input: "{}"})
		data, readErr := os.ReadFile(marker)
		if err != nil || !authorized || resp.IsError != deny || readErr != nil || string(data) != "x" {
			t.Fatalf("deny=%t response=%v err=%v marker=%q read=%v", deny, resp, err, data, readErr)
		}
	}
}

func checkDeclaredWrites(t *testing.T, ctx context.Context) {
	f := newStaticGrantFixture(t, "write", nil)
	dir := t.TempDir()
	f.c.projectDir = dir
	f.def.AllowedPaths = []string{dir}
	f.def.Tools = "write,bash"
	f.c.coreTools = tools.AllTools(tools.WithWorkDir(dir))
	runner := coordinatorDeclaredToolRunner{c: f.c}
	req := StructuredStepRequest{
		TaskID: f.todoID, Attempt: 1,
		Step:          ExecutionStep{ID: "save", Tool: "write", Effect: ExecutionEffectMutate},
		ResolvedInput: map[string]any{"file_path": "target", "content": "ok"},
	}
	result, err := runner.RunStructuredStep(ctx, req)
	data, readErr := os.ReadFile(filepath.Join(dir, "target"))
	if err != nil || result.ExitCode != 0 || readErr != nil || string(data) != "ok" {
		t.Fatalf("write=%+v err=%v data=%q read=%v", result, err, data, readErr)
	}
	req.Step = ExecutionStep{ID: "probe", Tool: "bash", Effect: ExecutionEffectMutate}
	req.ResolvedInput = map[string]any{"command": "touch forbidden"}
	_, err = runner.RunStructuredStep(ctx, req)
	entries, readErr := os.ReadDir(dir)
	if err == nil || !strings.Contains(err.Error(), "requires unavailable tool") || readErr != nil || len(entries) != 1 {
		t.Fatalf("bash err=%v files=%v read=%v", err, entries, readErr)
	}
}

func checkReviewedWrites(t *testing.T, ctx context.Context) {
	dir := t.TempDir()
	ctx = tools.SetToolsAllowed(ctx, []string{"write"})
	ctx = context.WithValue(ctx, tools.GuardRulesKey, []string{"review path"})
	for _, allow := range []bool{true, false} {
		path := "after"
		if !allow {
			path = "denied"
		}
		replacement := `{"file_path":"` + path + `","content":"ok"}`
		registry := hooks.NewHookRegistry()
		replacements, reviews := 0, 0
		registry.Register("before_tool_call", func(context.Context, hooks.HookPayload) hooks.HookResponse {
			replacements++
			return hooks.HookResponse{Result: hooks.HookReplace, Replacement: []byte(replacement)}
		})
		all := tools.AllTools(tools.WithWorkDir(dir), tools.WithAllowedPaths([]string{dir}), tools.WithHooks(registry))
		tools.SetGuardReviewer(all, func(_ context.Context, _, input string, _ []string) (bool, string, error) {
			reviews++
			if input != replacement {
				t.Fatalf("reviewed %q", input)
			}
			return allow, "fixture decision", nil
		})
		writes := tools.FilterTools(all, map[string]bool{"write": true})
		if len(writes) != 1 {
			t.Fatalf("write adapters=%d", len(writes))
		}
		resp := runManagedTool(t, ctx, writes[0], map[string]any{"file_path": "before", "content": "ok"})
		entries, err := os.ReadDir(dir)
		if replacements != 1 || reviews != 1 || resp.IsError == allow || err != nil || len(entries) != 1 || entries[0].Name() != "after" {
			t.Fatalf("hooks=%d reviews=%d response=%+v files=%v err=%v", replacements, reviews, resp, entries, err)
		}
	}
}

func checkRecordedUploads(t *testing.T, ctx context.Context, store lineage.Store, mode string) {
	dir := t.TempDir()
	sent := recordSCP(t)
	ctx = tools.SetToolsAllowed(ctx, []string{"scp"})
	tool := tools.NewScpTool(tools.WithAllowedPaths([]string{dir}))
	want := ""
	for _, body := range []string{"public", "sensitive"} {
		path := filepath.Join(dir, "report")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		labels := lineage.Labels{Trust: lineage.Trusted, Sensitivity: lineage.Public}
		if body == "sensitive" {
			labels.Sensitivity = lineage.Sensitive
		}
		version := managedVersion(t, store, lineage.File, path, body)
		if err := store.Record(ctx, lineage.Result{Target: version, Outcome: lineage.Confirmed, Labels: labels}); err != nil {
			t.Fatal(err)
		}
		resp := runManagedTool(t, ctx, tool, map[string]any{"source": path, "host": "localhost", "destination": "out"})
		blocked := mode == operationEnforce && body == "sensitive"
		if !blocked {
			want += "localhost:out:" + body
		}
		if resp.IsError != blocked || blocked && !strings.Contains(resp.Content, "operation_blocked") || sent() != want {
			t.Fatalf("response=%+v sent=%q want=%q", resp, sent(), want)
		}
	}
}

// A delegated retry changes the caller and the call ID, but cannot widen
// the parent's view grant when enforcement is active.
func checkDelegatedRetry(t *testing.T, ctx context.Context, mode string) {
	ctx = tools.WithInheritedOperationScope(tools.SetToolsAllowed(ctx, []string{"view"}))
	ctx = tools.SetToolsAllowed(ctx, []string{"view", "write"})
	for _, name := range []string{"view", "write"} {
		recorder := &recordingTool{name: name}
		tool := gateTestCoordinator().gatePolicyTools([]fantasy.AgentTool{recorder})[0]
		for i, subject := range []string{"worker", "delegate"} {
			attempt := context.WithValue(ctx, tools.AgentNameKey, subject)
			attempt = context.WithValue(attempt, executionAttemptKey{}, i+1)
			resp, err := tool.Run(attempt, fantasy.ToolCall{ID: subject, Name: name, Input: `{"path":"sample"}`})
			deny := mode == operationEnforce && name == "write"
			want := i + 1
			if deny {
				want = 0
			}
			if err != nil || resp.IsError != deny || deny && !strings.Contains(resp.Content, "operation_denied") || recorder.calls != want {
				t.Fatalf("%s %s response=%v err=%v calls=%d", name, subject, resp, err, recorder.calls)
			}
		}
	}
}
