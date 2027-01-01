//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"slices"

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
	// A delegated worker may have its own concrete tool list. Keep any
	// explicit request-level ceiling even when that list is replaced.
	ceiling := slices.Clone(GetToolsAllowed(ctx))
	return context.WithValue(ctx, operationLookupKey{}, OperationLookup(func(callCtx context.Context, op toolpolicy.Operation) (OperationAccess, string) {
		if ceiling != nil && !slices.Contains(ceiling, op.Scope().LogicalTool) {
			return OperationAccess{}, "operation_denied"
		}
		return lookup(callCtx, op)
	}))
}

func operationAccess(ctx context.Context, op toolpolicy.Operation) (OperationAccess, string) {
	if lookup, ok := ctx.Value(operationLookupKey{}).(OperationLookup); ok {
		return lookup(ctx, op)
	}
	return OperationAccess{}, ""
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
	if err == nil && ctx.Err() == nil {
		err = bound.finish.Settle()
	}
	return response, err
}

// Check before invoking a potentially expensive guard reviewer. The final
// policy check still reads fresh state after the guard returns.
func (t *coreTool) guardOperationAccess(ctx context.Context, input string) (OperationAccess, string) {
	if ctx.Value(operationLookupKey{}) == nil {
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
