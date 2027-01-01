package mcp

import (
	"context"
	"errors"

	"charm.land/fantasy"
	"github.com/mark3labs/mcp-go/client"

	"github.com/kjelly/hufu/internal/toolpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

type operationKey struct{}
type operationContext struct {
	trace      toolpolicy.Trace
	capability string
	record     func()
}

// WithOperation carries invocation metadata only. The manager owns the target
// and arguments, and always evaluates a fresh operation at dispatch.
func WithOperation(ctx context.Context, trace toolpolicy.Trace, capability string, record func()) context.Context {
	return context.WithValue(ctx, operationKey{}, operationContext{trace, capability, record})
}

// IsManagerTool restricts deferred worker authorization to the concrete adapter.
func IsManagerTool(tool fantasy.AgentTool) bool {
	_, ok := tool.(*mcpAgentTool)
	return ok
}

func (m *MCPToolManager) dispatchAuthorized(ctx context.Context, t MCPTool, cli *client.Client, digest, input string, runtime bool) (RuntimeToolResult, error) {
	meta, _ := ctx.Value(operationKey{}).(operationContext)
	scope := func(version string, _ map[string]any) toolpolicy.Scope {
		subject, _ := ctx.Value(tools.AgentNameKey).(string)
		caps := tools.GetToolsAllowed(ctx)
		if runtime {
			caps = []string{meta.capability}
		}
		return toolpolicy.Scope{
			Subject: subject, LogicalTool: t.Name, PolicyVersion: version,
			Destination:  t.ServerName + "/" + t.OrigName + "@" + digest,
			Capabilities: caps,
			Effects:      toolpolicy.Effects{Send: true, Execute: true, Unknown: true},
		}
	}
	if !tools.OperationPolicyEnabled(ctx) {
		tools.ObserveOperation(ctx, input, nil, scope)
		return callMCPToolResult(ctx, t, cli, input)
	}
	finish, reason := tools.CheckOperation(ctx, meta.trace, input, nil, scope)
	if reason != "" {
		tools.ReportToolExecutionDisposition(ctx, tools.ToolExecutionDisposition{Kind: "policy_denied", ReasonCode: reason, ToolName: t.Name, ToolCallID: meta.trace.CallID})
		return RuntimeToolResult{}, &toolAuthorizationError{cause: errors.New(reason)}
	}
	// Authorization may have waited for a human while the catalog changed.
	current, connected, err := m.resolveTool(t.Name, runtime)
	if err != nil || connected != cli {
		if err := finish.Settle(); err != nil {
			return RuntimeToolResult{}, err
		}
		return RuntimeToolResult{}, &toolDescriptorMismatchError{name: t.Name}
	}
	live, err := MCPToolDescriptorSHA256(current)
	if err != nil || live != digest {
		if err := finish.Settle(); err != nil {
			return RuntimeToolResult{}, err
		}
		return RuntimeToolResult{}, &toolDescriptorMismatchError{name: t.Name}
	}
	if meta.record != nil {
		meta.record()
	}
	result, err := callMCPToolResult(ctx, t, cli, input)
	if err == nil && !result.IsError && ctx.Err() == nil {
		err = finish.Settle()
	}
	return result, err
}
