package team

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/mcp"
	"github.com/kjelly/hufu/internal/toolpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

// Keep the test and benchmark on identical policy and transport boundaries.
// Setup is outside the timed loop. No provider or network is needed.
func runToolExecution(tb testing.TB, root context.Context, name string, iterations int) {
	tb.Helper()
	c := gateTestCoordinator()
	ctx := context.WithValue(root, tools.UnattendedKey, true)
	ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
	var tool fantasy.AgentTool
	var call fantasy.ToolCall
	var calls *int
	var input *string
	var wantInput string
	switch name {
	case "read", "write":
		recorder := &recordingTool{name: "view"}
		if name == "write" {
			recorder.name = "write"
		}
		ctx = tools.SetToolsAllowed(ctx, []string{recorder.name})
		ctx = context.WithValue(ctx, tools.AgentReadOnlyExecutionKey, true)
		tool = c.gatePolicyTools([]fantasy.AgentTool{recorder})[0]
		call = fantasy.ToolCall{Name: recorder.name, Input: `{"path":"sample"}`}
		calls, input, wantInput = &recorder.calls, &recorder.lastInput, call.Input
	case "mcp", "ungranted":
		target := gatewayTestTarget()
		transport := &gatewayTestExecutor{text: "ok"}
		grants := []string{dynamicToolGatewayName}
		if name == "mcp" {
			grants = append(grants, target.Name)
		}
		ctx = tools.SetToolsAllowed(ctx, grants)
		tool = newDynamicToolGateway(c, transport, []DynamicToolTarget{target})
		call = fantasy.ToolCall{Name: dynamicToolGatewayName, Input: `{"action":"call","target":"github__get_issue","arguments":{"owner":"kjelly","issue_number":"1","labels":[],"metadata":{"open":"false"}}}`}
		calls, input = &transport.calls, &transport.input
		wantInput = `{"issue_number":1,"labels":[],"metadata":{"open":false},"owner":"kjelly"}`
	default:
		tb.Fatal(name)
	}
	denial := map[string]string{"write": "side_effect:none", "ungranted": "dynamic_policy_denied"}[name]
	denied := denial != ""
	if b, ok := tb.(*testing.B); ok {
		b.ResetTimer()
	}
	for range iterations {
		resp, err := tool.Run(ctx, call)
		if err != nil || resp.IsError != denied || (denied && !strings.Contains(resp.Content, denial)) {
			tb.Fatalf("response=%+v err=%v", resp, err)
		}
	}
	wantCalls := iterations
	if denied {
		wantCalls = 0
	}
	if *calls != wantCalls || (!denied && *input != wantInput) {
		tb.Fatalf("calls=%d want %d, final input=%s", *calls, wantCalls, *input)
	}
}

var toolExecutionCases = []string{"read", "write", "mcp", "ungranted"}

func TestToolExecution(t *testing.T) {
	for _, name := range toolExecutionCases {
		t.Run(name, func(t *testing.T) { runToolExecution(t, t.Context(), name, 1) })
	}
}

func BenchmarkToolExecution(b *testing.B) {
	for _, name := range toolExecutionCases {
		b.Run(name, func(b *testing.B) { runToolExecution(b, b.Context(), name, b.N) })
	}
}

type operationVote func(toolpolicy.Operation) toolpolicy.Decision

func (v operationVote) Evaluate(op toolpolicy.Operation) toolpolicy.Decision { return v(op) }

func TestWorkerFinalOperation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		decision  toolpolicy.Decision
		wantCalls int
	}{
		{"allow", toolpolicy.Allow, 1}, {"deny", toolpolicy.Deny, 0}, {"blocked", toolpolicy.Ask, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := gateTestCoordinator()
			recorder := &recordingTool{name: "view"}
			executed := &executedToolCallRecorder{}
			ctx := withExecutedToolCallRecorder(t.Context(), executed)
			ctx = tools.SetToolsAllowed(ctx, []string{"view"})
			ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
			ctx = context.WithValue(ctx, todoIDKey{}, "task")
			ctx = context.WithValue(ctx, executionAttemptKey{}, 2)
			call := fantasy.ToolCall{ID: "call", Name: "view", Input: `{"file_path":"sample"}`}
			checks := 0
			ctx = tools.WithOperationPolicy(ctx, tools.OperationPolicy{Version: "v1", Rules: func(bool) toolpolicy.Evaluator {
				return operationVote(func(op toolpolicy.Operation) toolpolicy.Decision {
					checks++
					s := op.Scope()
					wantTrace := toolpolicy.Trace{TaskID: "task", AttemptID: "2", CallID: "call"}
					if op.Trace() != wantTrace || s.Subject != "worker" || s.LogicalTool != "view" ||
						s.PolicyVersion != "v1" || !slices.Equal(s.Capabilities, []string{"view"}) ||
						!s.Effects.Unknown || op.Arguments() != call.Input {
						t.Fatalf("unexpected operation %+v %+v %s", op.Trace(), s, op.Arguments())
					}
					return tc.decision
				})
			}})
			resp, err := c.gatePolicyTools([]fantasy.AgentTool{recorder})[0].Run(ctx, call)
			if err != nil || resp.IsError != (tc.wantCalls == 0) || checks != 1 || recorder.calls != tc.wantCalls ||
				len(executed.snapshot()) != tc.wantCalls || tc.decision == toolpolicy.Ask && !strings.Contains(resp.Content, "blocked") {
				t.Fatalf("response=%+v err=%v checks=%d calls=%d", resp, err, checks, recorder.calls)
			}
		})
	}
}

func TestDeclaredToolFinalOperation(t *testing.T) {
	for _, name := range []string{"allow", "deny", "changed target"} {
		t.Run(name, func(t *testing.T) {
			f := newStaticGrantFixture(t, "write", nil)
			dir := t.TempDir()
			f.c.projectDir = dir
			f.def.AllowedPaths = []string{dir}
			hooksCalled, checks := 0, 0
			registry := hooks.NewHookRegistry()
			registry.Register("before_tool_call", func(context.Context, hooks.HookPayload) hooks.HookResponse {
				hooksCalled++
				if name == "changed target" {
					return hooks.HookResponse{Result: hooks.HookReplace, Replacement: []byte(`{"content":"ok","file_path":"other"}`)}
				}
				return hooks.HookResponse{}
			})
			f.c.coreTools = tools.AllTools(tools.WithWorkDir(dir), tools.WithHooks(registry))
			ctx := tools.WithOperationPolicy(t.Context(), tools.OperationPolicy{Rules: func(bool) toolpolicy.Evaluator {
				return operationVote(func(op toolpolicy.Operation) toolpolicy.Decision {
					checks++
					if op.Trace().TaskID != f.todoID || op.Trace().AttemptID != "1" || op.Trace().CallID == "" || !slices.Equal(op.Scope().Writes, []string{"target"}) {
						t.Fatalf("operation %+v %+v", op.Trace(), op.Scope())
					}
					if name == "deny" {
						return toolpolicy.Deny
					}
					return toolpolicy.Allow
				})
			}})
			result, err := (&coordinatorDeclaredToolRunner{c: f.c}).RunStructuredStep(ctx, StructuredStepRequest{
				TaskID: f.todoID, Attempt: 1,
				Step:          ExecutionStep{ID: "save", Tool: "write", Effect: ExecutionEffectMutate},
				ResolvedInput: map[string]any{"file_path": "target", "content": "ok"},
			})
			entries, readErr := os.ReadDir(dir)
			if err != nil || readErr != nil || hooksCalled != 1 || checks != 1 && name != "changed target" {
				t.Fatalf("result=%+v err=%v read=%v hooks=%d checks=%d", result, err, readErr, hooksCalled, checks)
			}
			if name == "allow" {
				data, err := os.ReadFile(filepath.Join(dir, "target"))
				if result.ExitCode != 0 || len(entries) != 1 || err != nil || string(data) != "ok" {
					t.Fatalf("result=%+v files=%v data=%s err=%v", result, entries, data, err)
				}
			} else if len(entries) != 0 || result.ExitCode == 0 || result.PolicyVerdict != "denied" || name == "changed target" && checks != 0 {
				t.Fatalf("result=%+v files=%v checks=%d", result, entries, checks)
			}
		})
	}
}

func mcpWorkerInvocation(t *testing.T, c *Coordinator, fake *mcpActionFake, path string) (string, string, func(context.Context, string) bool) {
	t.Helper()
	manager := newMCPActionManager(t, fake)
	descriptor := manager.SnapshotToolDescriptors()[0]
	name := descriptor.Name
	digest, err := mcp.MCPToolDescriptorSHA256(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	tool := manager.AsAgentTools()[0]
	if path == "gateway" {
		tool = newDynamicToolGateway(c, manager, []DynamicToolTarget{{Name: name, Server: descriptor.ServerName, NativeName: descriptor.OrigName, InputSchema: descriptor.InputSchema, DescriptorSHA256: digest}})
	}
	gated := c.gatePolicyTools([]fantasy.AgentTool{tool})[0]
	return name, digest, func(ctx context.Context, payload string) bool {
		ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
		ctx = context.WithValue(ctx, todoIDKey{}, "task")
		ctx = context.WithValue(ctx, executionAttemptKey{}, 1)
		ctx = tools.SetToolsAllowed(ctx, []string{name, dynamicToolGatewayName})
		if path == "gateway" {
			payload = `{"action":"call","target":"` + name + `","arguments":` + payload + `}`
		}
		resp, err := gated.Run(ctx, fantasy.ToolCall{ID: "call", Name: tool.Info().Name, Input: payload})
		if err != nil {
			t.Fatal(err)
		}
		if resp.IsError {
			t.Log(resp.Content)
		}
		return !resp.IsError
	}
}

func TestMCPFinalOperation(t *testing.T) {
	for _, path := range []string{"static", "gateway", "runtime"} {
		t.Run(path, func(t *testing.T) {
			fake := newMCPActionFake(collectDebugTool("v1"))
			c := gateTestCoordinator()
			var invoke func(context.Context, string) bool
			var name, digest string
			if path == "runtime" {
				coord, _, provider := newMCPCatalogActionRuntime(t, fake, true)
				binding, _ := provider.boundTarget()
				name, digest = binding.logicalName, binding.descriptorSHA256
				invoke = func(ctx context.Context, payload string) bool {
					task, item := addCatalogActionTodo(coord, mcpCatalogActionTask(payload))
					_, err := coord.executeRuntimeAction(ctx, task, item.ID)
					return err == nil
				}
			} else {
				name, digest, invoke = mcpWorkerInvocation(t, c, fake, path)
			}
			checks := 0
			var approved [32]byte
			ctx := tools.WithOperationPolicy(t.Context(), tools.OperationPolicy{Version: "v1", Rules: func(bool) toolpolicy.Evaluator {
				return operationVote(func(op toolpolicy.Operation) toolpolicy.Decision {
					checks++
					s := op.Scope()
					if s.LogicalTool != name || s.Subject == "" || s.Destination != "diagnostics/collect_debug@"+digest || !s.Effects.Send || !s.Effects.Unknown || op.Trace().CallID == "" || op.Trace().TaskID == "" {
						t.Fatalf("scope=%+v trace=%+v", s, op.Trace())
					}
					if op.Arguments() == `{"service":"api"}` {
						approved = op.Fingerprint()
						return toolpolicy.Allow
					}
					if op.Arguments() != `{"service":"other"}` || op.Fingerprint() == approved {
						t.Fatalf("unexpected operation %s", op.Arguments())
					}
					return toolpolicy.Deny
				})
			}})
			ledger := operationLedger{store: newBorrowTestStore(t, t.TempDir()), family: "request"}
			ctx = tools.WithOperationLookup(ctx, ledger.lookup)
			if !invoke(ctx, `{"service":"api"}`) || fake.calls.Load() != 1 || checks != 1 {
				t.Fatalf("allow: calls=%d checks=%d", fake.calls.Load(), checks)
			}
			if invoke(ctx, `{"service":"other"}`) || fake.calls.Load() != 1 || checks != 2 {
				t.Fatalf("changed payload: calls=%d checks=%d", fake.calls.Load(), checks)
			}
			if invoke(ctx, `{ "service": "other" }`) || fake.calls.Load() != 1 || checks != 2 {
				t.Fatalf("refused retry: calls=%d checks=%d", fake.calls.Load(), checks)
			}
			if !invoke(ctx, `{"service":"api"}`) || fake.calls.Load() != 2 || checks != 3 {
				t.Fatalf("settled operation: calls=%d checks=%d", fake.calls.Load(), checks)
			}
		})
	}
}
