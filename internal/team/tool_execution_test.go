package team

import (
	"context"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/tools"
)

// Keep the test and benchmark on identical policy and transport boundaries.
// Setup is outside the timed loop. No provider or network is needed.
func runToolExecution(tb testing.TB, name string, iterations int) {
	tb.Helper()
	c := gateTestCoordinator()
	ctx := context.WithValue(tb.Context(), tools.UnattendedKey, true)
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
		t.Run(name, func(t *testing.T) { runToolExecution(t, name, 1) })
	}
}

func BenchmarkToolExecution(b *testing.B) {
	for _, name := range toolExecutionCases {
		b.Run(name, func(b *testing.B) { runToolExecution(b, name, b.N) })
	}
}
