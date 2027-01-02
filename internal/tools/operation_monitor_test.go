//go:build linux || darwin

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/toolpolicy"
)

func TestOperationPolicyLayers(t *testing.T) {
	const canary = "layer-canary"
	for _, tc := range []struct {
		name           string
		enforce        bool
		vote           toolpolicy.Decision
		lookupReason   string
		timeout        bool
		wantLayers     string
		reviews, calls int
	}{
		{"local deny", true, toolpolicy.Deny, "", false, "rules", 0, 0},
		{"local shadow", false, toolpolicy.Deny, "", false, "rules,semantic", 1, 1},
		{"ledger deny", true, toolpolicy.Allow, "operation_denied", false, "rules,environment", 0, 0},
		{"ledger shadow", false, toolpolicy.Allow, "operation_denied", false, "rules,environment,semantic", 1, 1},
		{"timeout", true, toolpolicy.Allow, "", true, "rules,environment,semantic", 1, 0},
		{"allow and recheck", true, toolpolicy.Allow, "", false, "rules,environment,semantic,rules,environment", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var layers []string
			var calls, reviews, lookups int
			policy := OperationPolicy{Version: "v1", Rules: func(bool) toolpolicy.Evaluator {
				return operationRule(func(toolpolicy.Operation) toolpolicy.Decision { return tc.vote })
			}}
			ctx := WithOperationMonitoring(t.Context(), policy, tc.enforce, func(o OperationObservation) {
				layers = append(layers, o.Layer)
				raw, err := json.Marshal(o)
				if err != nil || strings.Contains(string(raw), canary) {
					t.Fatal("unexpected observation", err)
				}
				if o.Layer == "semantic" && tc.timeout && o.Reason != "review_timeout" {
					t.Fatal(o.Reason)
				}
			})
			ctx = WithOperationLookup(ctx, func(context.Context, toolpolicy.Operation) (OperationAccess, string) {
				lookups++
				return OperationAccess{}, tc.lookupReason
			})
			ctx = SetToolsAllowed(ctx, []string{"probe"})
			ctx = context.WithValue(ctx, GuardRulesKey, []string{"review input"})
			tool := &coreTool{info: fantasy.ToolInfo{Name: "probe"}, guardReviewer: func(ctx context.Context, _, _ string, _ []string) (bool, string, error) {
				reviews++
				if deadline, ok := ctx.Deadline(); tc.enforce && (!ok || time.Until(deadline) > 30*time.Second) {
					t.Fatal("no review deadline")
				}
				if tc.timeout {
					return true, canary, context.DeadlineExceeded
				}
				return true, canary, nil
			}, handler: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				calls++
				return fantasy.NewTextResponse("ok"), nil
			}}
			resp, err := tool.Run(ctx, fantasy.ToolCall{Name: "probe", Input: "{}"})
			if err != nil || strings.Contains(resp.Content, canary) || resp.IsError != (tc.calls == 0) || calls != tc.calls || reviews != tc.reviews || strings.Join(layers, ",") != tc.wantLayers || lookups != strings.Count(tc.wantLayers, "environment") {
				t.Fatalf("response=%+v err=%v layers=%v reviews=%d calls=%d lookups=%d", resp, err, layers, reviews, calls, lookups)
			}
		})
	}
}

// Only enforcement masks a denial. Off and log_only return the same explanation.
func TestOperationPolicyGuardMessages(t *testing.T) {
	const canary = "reviewer-canary"
	for _, tc := range []struct {
		name, rule, baseline, enforced string
		err                            error
	}{
		{"denied", "review input", "Guard rule violation: " + canary, "Guard rule violation", nil},
		{"review error", "review input", "Guard review unavailable (" + canary + "); tool call denied. Retry or use a different approach that does not require review.", "Guard review unavailable", errors.New(canary)},
		{"rule match", "deny_tool_input_regex: input", "Deterministic guard violation: tool \"probe\" input matched deterministic guard rule", "Deterministic guard violation", nil},
		{"bad rule", "deny_tool_input_regex: (" + canary, "", "deterministic guard configuration error; tool call denied", nil},
	} {
		for _, mode := range []string{"off", "log_only", "enforce"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				policy := OperationPolicy{Version: "v1", Rules: func(bool) toolpolicy.Evaluator {
					return operationRule(func(toolpolicy.Operation) toolpolicy.Decision { return toolpolicy.Allow })
				}}
				ctx := SetToolsAllowed(t.Context(), []string{"probe"})
				if mode != "off" {
					ctx = WithOperationMonitoring(ctx, policy, mode == "enforce", func(OperationObservation) {})
				}
				ctx = context.WithValue(ctx, GuardRulesKey, []string{tc.rule})
				tool := &coreTool{info: fantasy.ToolInfo{Name: "probe"}, guardReviewer: func(context.Context, string, string, []string) (bool, string, error) {
					return false, canary, tc.err
				}}
				got := tool.guardError(ctx, `{"value":"input"}`)
				if mode == "enforce" {
					if got != tc.enforced {
						t.Fatalf("enforced denial=%q", got)
					}
					return
				}
				if tc.baseline == "" {
					if !strings.HasPrefix(got, tc.enforced+": ") || !strings.Contains(got, canary) {
						t.Fatalf("configuration error lost its cause: %q", got)
					}
				} else if got != tc.baseline {
					t.Fatalf("baseline denial=%q", got)
				}
			})
		}
	}
}
