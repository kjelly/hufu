//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"slices"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/toolpolicy"
)

// OperationAccess is supplied by the invocation owner. A stored approval
// satisfies only ASK, never the initial rules or their post-approval recheck.
type OperationAccess struct {
	Approved, Refused bool
	Refuse            func(human bool) error
	Failure           func() error
	Reserve           func(useStored bool) (OperationFinish, string)
}

type OperationLookup func(context.Context, toolpolicy.Operation) (OperationAccess, string)
type operationLookupKey struct{}

func WithOperationLookup(ctx context.Context, lookup OperationLookup) context.Context {
	ctx = context.WithValue(ctx, operationLookupKey{}, lookup)
	if GetToolsAllowed(ctx) == nil {
		return ctx
	}
	return WithInheritedOperationScope(ctx)
}

// WithInheritedOperationScope captures the delegator's tool ceiling before
// the child installs its own allowlist. Nested delegations intersect every
// ancestor's restrictions without turning a parent tool into a child grant.
func WithInheritedOperationScope(ctx context.Context) context.Context {
	lookup, ok := ctx.Value(operationLookupKey{}).(OperationLookup)
	if !ok {
		return ctx
	}
	ceiling := slices.Clone(GetToolsAllowed(ctx))
	return context.WithValue(ctx, operationLookupKey{}, OperationLookup(func(callCtx context.Context, op toolpolicy.Operation) (OperationAccess, string) {
		if !slices.Contains(ceiling, op.Scope().LogicalTool) {
			return OperationAccess{}, "operation_denied"
		}
		return lookup(callCtx, op)
	}))
}

func operationAccess(ctx context.Context, op toolpolicy.Operation) (OperationAccess, string) {
	m := monitorFrom(ctx)
	if m != nil {
		if reason := m.checkRules(op); reason != "" && (m.enforce || !OperationPolicyEnabled(ctx)) {
			return OperationAccess{}, reason
		}
	}
	lookup, ok := ctx.Value(operationLookupKey{}).(OperationLookup)
	if !ok {
		return OperationAccess{}, checkUpload(ctx, op, OperationAccess{})
	}
	if m == nil {
		return lookup(ctx, op)
	}
	start := time.Now()
	access, reason := lookup(ctx, op)
	code := reason
	switch reason {
	case "":
		code = "allow"
		if access.Refused {
			code = "operation_refused"
		}
	case "operation_denied", "operation_delegation_required", "operation_state_busy", "operation_state_error", "operation_evaluation_exhausted", "operation_reconciliation_required":
	default:
		code = "operation_error"
	}
	m.record("environment", code, start)
	if reason == "" {
		reason = checkUpload(ctx, op, access)
	}
	return access, reason
}

func (a OperationAccess) deny(human bool) string {
	if a.Refuse != nil {
		if a.Refuse(human) != nil {
			return "operation_state_error"
		}
		if human {
			return "operation_refused"
		}
	}
	return "operation_denied"
}

func (a OperationAccess) failure() string {
	if a.Failure != nil && a.Failure() != nil {
		return "operation_state_error"
	}
	return "operation_error"
}

// OperationFinish clears the dispatch reservation only once the adapter has
// a definite outcome. Transport loss, cancellation and panic leave it open.
type OperationFinish func() error

func (finish OperationFinish) Settle() error {
	if finish != nil && finish() != nil {
		return errors.New("operation_reconciliation_required")
	}
	return nil
}

func (bound workerOperation) complete(ctx context.Context, response fantasy.ToolResponse, err error) (fantasy.ToolResponse, error) {
	// Adapters may return a timeout as an error response with no Go error.
	// Without a verified no-effect signal, leave that dispatch unresolved.
	if err == nil && !response.IsError && ctx.Err() == nil {
		err = bound.finish.Settle()
	}
	return response, err
}

// Check before invoking a potentially expensive guard reviewer. The final
// policy check still reads fresh state after the guard returns.
func (t *coreTool) guardOperationAccess(ctx context.Context, input string) (OperationAccess, string) {
	if !OperationPolicyEnabled(ctx) || ctx.Value(operationLookupKey{}) == nil {
		return OperationAccess{}, ""
	}
	p, _ := ctx.Value(operationPolicyKey{}).(OperationPolicy)
	snapshot, reason := operationSnapshot(toolpolicy.Trace{}, input, t.info.Parameters, p.Version, func(version string, args map[string]any) toolpolicy.Scope {
		return operationScope(ctx, t, version, args)
	})
	if reason != "" {
		return OperationAccess{}, reason
	}
	op, err := snapshot()
	if err != nil {
		return OperationAccess{}, "operation_error"
	}
	return operationAccess(ctx, op)
}

func (a OperationAccess) guardFailure(transient bool, message string) string {
	if a.Refuse == nil {
		return message
	}
	if transient {
		return a.failure() + ": " + message
	}
	return a.deny(false) + ": " + message
}
