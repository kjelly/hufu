//go:build linux || darwin

package tools

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/toolpolicy"
)

// OperationPolicy is injected per execution. Rules selects pure evaluators for
// the initial check and for the same operation after one explicit approval.
type OperationPolicy struct {
	Version string
	Rules   func(approved bool) toolpolicy.Evaluator
	Approve func(context.Context, toolpolicy.Operation) (bool, error)
}

type operationPolicyKey struct{}

func WithOperationPolicy(ctx context.Context, p OperationPolicy) context.Context {
	return context.WithValue(ctx, operationPolicyKey{}, p)
}

func OperationPolicyEnabled(ctx context.Context) bool {
	return ctx.Value(operationPolicyKey{}) != nil
}

type workerOperation struct {
	trace       toolpolicy.Trace
	name, input string
	record      func()
}

// RunWithOperationPolicy binds the input already admitted by the worker gate.
// Only coreTool can defer its check until after before_tool_call and guards.
func RunWithOperationPolicy(ctx context.Context, tool fantasy.AgentTool, call fantasy.ToolCall, trace toolpolicy.Trace, record func()) (fantasy.ToolResponse, error) {
	bound := workerOperation{trace: trace, name: tool.Info().Name, input: call.Input, record: record}
	if core, ok := tool.(*coreTool); ok {
		return core.run(ctx, call, &bound)
	}
	if denial, denied := bound.authorize(ctx, tool, call); denied {
		return denial, nil
	}
	return tool.Run(ctx, call)
}

func (bound workerOperation) authorize(ctx context.Context, tool fantasy.AgentTool, call fantasy.ToolCall) (fantasy.ToolResponse, bool) {
	reason := "operation_changed"
	// Never replay the outer gate: it has already reserved the sequence slot.
	if bound.input == call.Input && bound.name == tool.Info().Name {
		reason = checkOperation(ctx, tool, call, bound.trace)
	}
	if reason != "" {
		ReportToolExecutionDisposition(ctx, ToolExecutionDisposition{Kind: "policy_denied", ReasonCode: reason, ToolName: bound.name, ToolCallID: call.ID})
		return fantasy.NewTextErrorResponse(reason + ": tool was not executed"), true
	}
	if bound.record != nil {
		bound.record()
	}
	return fantasy.ToolResponse{}, false
}

func checkOperation(ctx context.Context, tool fantasy.AgentTool, call fantasy.ToolCall, trace toolpolicy.Trace) string {
	var parameters map[string]any
	if IsBuiltInTool(tool) {
		parameters = tool.Info().Parameters
	}
	return CheckOperation(ctx, trace, call.Input, parameters, func(version string, args map[string]any) toolpolicy.Scope {
		return operationScope(ctx, tool, version, args)
	})
}

// CheckOperation evaluates a final input and rechecks its trusted scope after
// approval. Only built-ins need the case-insensitive parameter guard.
func CheckOperation(ctx context.Context, trace toolpolicy.Trace, input string, builtinParameters map[string]any, scope func(string, map[string]any) toolpolicy.Scope) string {
	p, _ := ctx.Value(operationPolicyKey{}).(OperationPolicy)
	if p.Rules == nil || ctx.Err() != nil {
		return "operation_error"
	}
	if input == "" {
		input = "{}"
	}
	// Reject duplicate keys and preserve integer precision in the snapshot.
	var args map[string]any
	decoder := json.NewDecoder(strings.NewReader(input))
	decoder.UseNumber()
	if !jsontext.Value(input).IsValid() || decoder.Decode(&args) != nil || args == nil {
		return "operation_invalid_input"
	}
	if builtinParameters != nil && hasFoldedParameter(args, builtinParameters) {
		return "operation_invalid_input"
	}
	snapshot := func() (toolpolicy.Operation, error) {
		return toolpolicy.New(trace, scope(p.Version, args), args, toolpolicy.Effects{})
	}
	op, err := snapshot()
	if err != nil {
		return "operation_error"
	}
	evaluate := func(approved bool) toolpolicy.Decision {
		return toolpolicy.Rules{p.Rules(approved)}.Evaluate(op)
	}
	decision := evaluate(false)
	if decision == toolpolicy.Ask {
		if p.Approve == nil || IsUnattended(ctx) || processUnattended.Load() || !IsInteractiveEnvironment() || ctx.Err() != nil {
			return "operation_blocked"
		}
		ok, err := p.Approve(ctx, op)
		if err != nil || ctx.Err() != nil {
			return "operation_error"
		}
		if !ok {
			return "operation_denied"
		}
		decision = evaluate(true)
	}
	if ctx.Err() != nil {
		return "operation_error"
	}
	switch decision {
	case toolpolicy.Allow:
		// Approval applies only to the exact operation that was evaluated.
		current, err := snapshot()
		if err != nil || current.Fingerprint() != op.Fingerprint() {
			return "operation_changed"
		}
		return ""
	case toolpolicy.Ask:
		return "operation_blocked"
	case toolpolicy.Deny:
		return "operation_denied"
	default:
		return "operation_error"
	}
}

// hasFoldedParameter finds keys that differ from a parameter only in case.
// Built-in handlers decode them as that parameter, so they could redirect the
// call away from the target the policy evaluated.
func hasFoldedParameter(args, parameters map[string]any) bool {
	for key := range args {
		if _, exact := parameters[key]; exact {
			continue
		}
		for name := range parameters {
			if strings.EqualFold(key, name) {
				return true
			}
		}
	}
	return false
}

func operationScope(ctx context.Context, tool fantasy.AgentTool, version string, args map[string]any) toolpolicy.Scope {
	subject, _ := ctx.Value(AgentNameKey).(string)
	scope := toolpolicy.Scope{Subject: subject, LogicalTool: tool.Info().Name, PolicyVersion: version, Capabilities: GetToolsAllowed(ctx)}
	if IsBuiltInTool(tool) {
		workspace := DescribeToolWorkspaceScope(tool)
		scope.Effects.Read = workspace.MayReadWorkspace
		scope.Effects.Write = workspace.MayWriteWorkspace
		// A workspace capability alone does not identify a resource. Only
		// project a single path when the built-in schema owns that argument.
		var path string
		if _, ok := tool.Info().Parameters["file_path"]; ok {
			path, _ = args["file_path"].(string)
		}
		scope.Effects.Unknown = path == "" && (workspace.MayReadWorkspace || workspace.MayWriteWorkspace)
		if path != "" && workspace.MayReadWorkspace {
			scope.Reads = []string{path}
		}
		if path != "" && workspace.MayWriteWorkspace {
			scope.Writes = []string{path}
		}
		switch scope.LogicalTool {
		case "bash", "sudo", "golang", "wait_for":
			scope.Effects.Execute = true
			scope.Effects.Unknown = true
		case "ssh":
			scope.Effects.Execute = true
			scope.Effects.Send = true
			scope.Effects.Unknown = true
		case "scp":
			scope.Effects.Send = true
			scope.Effects.Unknown = true
		case "fetch", "download", "agentic_fetch", "web_fetch", "web_search":
			scope.Effects.Send = true
			scope.Destination, _ = args["url"].(string)
			scope.Effects.Unknown = scope.Effects.Unknown || scope.Destination == ""
		}
	}
	return scope
}
