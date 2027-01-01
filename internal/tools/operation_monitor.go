//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"sync"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/toolpolicy"
)

// OperationObservation deliberately has no place for model text, resource
// names, arguments, identities or provider errors. A nil cost is unknown.
type OperationObservation struct {
	Layer, Reason string
	Elapsed       time.Duration
	ModelCalls    int
	CostMicros    *int64
}

type operationMonitorKey struct{}
type operationMonitor struct {
	enforce bool
	policy  OperationPolicy
	report  func(OperationObservation)
}

func WithOperationMonitoring(ctx context.Context, p OperationPolicy, enforce bool, report func(OperationObservation)) context.Context {
	if enforce {
		ctx = WithOperationPolicy(ctx, p)
	}
	return context.WithValue(ctx, operationMonitorKey{}, &operationMonitor{enforce: enforce, policy: p, report: report})
}

// Shadow identity is for constructing the observed scope only. In particular,
// it must not change the AgentNameKey seen by baseline permission checks.
type observedSubjectKey struct{}
type observedSubject struct{ original, subject string }

func WithOperationSubject(ctx context.Context, subject string) context.Context {
	if OperationPolicyEnabled(ctx) {
		return context.WithValue(ctx, AgentNameKey, subject)
	}
	if monitorFrom(ctx) != nil {
		original, _ := ctx.Value(AgentNameKey).(string)
		return context.WithValue(ctx, observedSubjectKey{}, observedSubject{original, subject})
	}
	return ctx
}

func OperationSubject(ctx context.Context) string {
	name, _ := ctx.Value(AgentNameKey).(string)
	if observed, ok := ctx.Value(observedSubjectKey{}).(observedSubject); ok && !OperationPolicyEnabled(ctx) && name == observed.original {
		return observed.subject
	}
	return name
}

func OperationMonitored(ctx context.Context) bool { return monitorFrom(ctx) != nil }

func monitorFrom(ctx context.Context) *operationMonitor {
	m, _ := ctx.Value(operationMonitorKey{}).(*operationMonitor)
	return m
}

func (m *operationMonitor) record(layer, reason string, start time.Time) {
	if m != nil {
		m.report(OperationObservation{Layer: layer, Reason: reason, Elapsed: time.Since(start), CostMicros: new(int64)})
	}
}

// ObserveToolOperation is for baseline adapters only. Core tools and the MCP
// manager observe their own final arguments after hooks and resolution.
func ObserveToolOperation(ctx context.Context, tool fantasy.AgentTool, call fantasy.ToolCall) {
	if monitorFrom(ctx) == nil {
		return
	}
	if _, core := tool.(*coreTool); core {
		return
	}
	ObserveOperation(ctx, call.Input, nil, func(version string, args map[string]any) toolpolicy.Scope {
		return operationScope(ctx, tool, version, args)
	})
}

// ObserveOperation never invokes approval, refuses, reserves or settles.
// Returning no decision makes the baseline dispatch independent of the probe.
func ObserveOperation(ctx context.Context, input string, params map[string]any, scope func(string, map[string]any) toolpolicy.Scope) {
	m := monitorFrom(ctx)
	if m == nil {
		return
	}
	start := time.Now()
	snapshot, reason := operationSnapshot(toolpolicy.Trace{}, input, params, m.policy.Version, scope)
	if reason != "" {
		m.record("rules", reason, start)
		return
	}
	op, err := snapshot()
	if err != nil {
		m.record("rules", "operation_error", start)
		return
	}
	_, _ = operationAccess(ctx, op)
}

func (m *operationMonitor) checkRules(op toolpolicy.Operation) string {
	start := time.Now()
	reason := ""
	switch (toolpolicy.Rules{m.policy.Rules(false)}).Evaluate(op) {
	case toolpolicy.Deny:
		reason = "operation_denied"
	case toolpolicy.Error:
		reason = "operation_error"
	case toolpolicy.Ask:
		reason = "operation_blocked"
	}
	if reason == "" {
		m.record("rules", "allow", start)
	} else {
		m.record("rules", reason, start)
	}
	return reason
}

type guardMeterKey struct{}
type guardMeter struct {
	sync.Mutex
	enforce  bool
	attempts int
	calls    int
	cost     int64
	settled  int
}

// AdmitGuardModelCall shares the guard's deadline and the provider's ordinary
// monetary budget. Only enforcement can narrow the existing call budget.
func AdmitGuardModelCall(ctx context.Context) error {
	meter, _ := ctx.Value(guardMeterKey{}).(*guardMeter)
	if meter == nil {
		return nil
	}
	meter.Lock()
	defer meter.Unlock()
	if meter.enforce && meter.attempts >= 1 {
		return errors.New("guard review call budget exhausted")
	}
	meter.attempts++
	return nil
}

func SettleGuardModelCall(ctx context.Context, cost *int64) {
	meter, _ := ctx.Value(guardMeterKey{}).(*guardMeter)
	if meter == nil {
		return
	}
	meter.Lock()
	defer meter.Unlock()
	meter.calls++
	if cost == nil {
		return
	}
	meter.settled++
	meter.cost += *cost
}

func (t *coreTool) reviewGuard(ctx context.Context, input string, rules []string) (bool, error) {
	m := monitorFrom(ctx)
	if m == nil {
		approved, _, err := t.guardReviewer(ctx, t.info.Name, input, rules)
		return approved, err
	}
	start := time.Now()
	meter := &guardMeter{enforce: m.enforce}
	ctx = context.WithValue(ctx, guardMeterKey{}, meter)
	if meter.enforce {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	approved, _, err := t.guardReviewer(ctx, t.info.Name, input, rules)
	if meter.enforce && ctx.Err() != nil {
		err = ctx.Err()
	}
	reason := "allow"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "review_timeout"
	case err != nil:
		reason = "review_error"
	case !approved:
		reason = "review_denied"
	}
	meter.Lock()
	o := OperationObservation{Layer: "semantic", Reason: reason, Elapsed: time.Since(start), ModelCalls: meter.calls}
	if meter.calls == meter.settled {
		o.CostMicros = new(meter.cost)
	}
	meter.Unlock()
	m.report(o)
	return approved, err
}
