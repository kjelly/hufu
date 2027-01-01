//go:build linux || darwin

package tools

import (
	"context"
	"os"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/toolpolicy"
)

// Exercise the real hook dispatcher and permission/guard ordering without a model.
func TestCoreToolReviewsHookReplacement(t *testing.T) {
	const original = `{"path":"before"}`
	const replacement = `{"path":"after"}`
	for _, tc := range []struct {
		name      string
		approve   bool
		wantCalls int
	}{
		{"allow", true, 1},
		{"deny", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := hooks.NewHookRegistry()
			var hookCalls, reviews, calls int
			registry.Register("before_tool_call", func(_ context.Context, payload hooks.HookPayload) hooks.HookResponse {
				hookCalls++
				if string(payload.Args) != original {
					t.Fatalf("hook input = %s", payload.Args)
				}
				return hooks.HookResponse{Result: hooks.HookReplace, Replacement: []byte(replacement)}
			})
			tool := &coreTool{
				info:  fantasy.ToolInfo{Name: "probe", Parameters: map[string]any{"path": map[string]any{"type": "string"}}},
				hooks: registry,
				guardReviewer: func(_ context.Context, _, input string, _ []string) (bool, string, error) {
					reviews++
					if input != replacement {
						t.Fatalf("reviewed input = %s", input)
					}
					return tc.approve, "fixture decision", nil
				},
				handler: func(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
					calls++
					if call.Input != replacement {
						t.Fatalf("executed input = %s", call.Input)
					}
					return fantasy.NewTextResponse("ok"), nil
				},
			}
			ctx := SetToolsAllowed(t.Context(), []string{"probe"})
			ctx = context.WithValue(ctx, GuardRulesKey, []string{"review path"})
			resp, err := tool.Run(ctx, fantasy.ToolCall{Name: "probe", Input: original})
			if err != nil || resp.IsError == tc.approve || hookCalls != 1 || reviews != 1 || calls != tc.wantCalls {
				t.Fatalf("response=%+v err=%v hooks=%d reviews=%d calls=%d", resp, err, hookCalls, reviews, calls)
			}
		})
	}
}

func TestCoreToolFinalPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, replacement, rule string
		reviewer                GuardReviewFn
		wantCalls               int
	}{
		{"normalized replacement", `{"count":"2"}`, "", nil, 1},
		{"invalid replacement", `{"count":"wrong"}`, "", nil, 0},
		{"missing reviewer", `{"count":2}`, "review count", nil, 0},
		{"invalid rule", `{"count":2}`, "deny_tool_input_regex: [", nil, 0},
		{"timeout", `{"count":2}`, "review count", func(context.Context, string, string, []string) (bool, string, error) {
			return false, "", context.DeadlineExceeded
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := hooks.NewHookRegistry()
			registry.Register("before_tool_call", func(context.Context, hooks.HookPayload) hooks.HookResponse {
				return hooks.HookResponse{Result: hooks.HookReplace, Replacement: []byte(tc.replacement)}
			})
			calls := 0
			tool := &coreTool{info: fantasy.ToolInfo{Name: "probe", Parameters: map[string]any{"count": map[string]any{"type": "number"}}}, hooks: registry, guardReviewer: tc.reviewer, handler: func(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
				calls++
				if call.Input != `{"count":2}` {
					t.Errorf("handler got %s", call.Input)
				}
				return fantasy.NewTextResponse("ok"), nil
			}}
			ctx := SetToolsAllowed(t.Context(), []string{"probe"})
			if tc.rule != "" {
				ctx = context.WithValue(ctx, GuardRulesKey, []string{tc.rule})
			}
			checks := 0
			ctx = WithOperationPolicy(ctx, OperationPolicy{Rules: func(bool) toolpolicy.Evaluator {
				return operationRule(func(op toolpolicy.Operation) toolpolicy.Decision {
					checks++
					if op.Arguments() != `{"count":2}` {
						t.Errorf("evaluated %s", op.Arguments())
					}
					return toolpolicy.Allow
				})
			}})
			resp, err := tool.Run(ctx, fantasy.ToolCall{Name: "probe", Input: `{"count":1}`})
			if err != nil || resp.IsError != (tc.wantCalls == 0) || checks != tc.wantCalls || calls != tc.wantCalls {
				t.Fatalf("response=%+v err=%v calls=%d", resp, err, calls)
			}
		})
	}
}

type operationRule func(toolpolicy.Operation) toolpolicy.Decision

func (r operationRule) Evaluate(op toolpolicy.Operation) toolpolicy.Decision { return r(op) }

func TestCoreToolOperationApproval(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		first, second          toolpolicy.Decision
		unattended             bool
		wantReviews, wantCalls int
		wantReason             string
	}{
		{"allow", toolpolicy.Allow, 0, false, 0, 1, ""},
		{"invalid", 0, 0, false, 0, 0, "operation_error"},
		{"deny", toolpolicy.Deny, 0, false, 0, 0, "operation_denied"},
		{"approved", toolpolicy.Ask, toolpolicy.Allow, false, 1, 1, ""},
		{"revoked", toolpolicy.Ask, toolpolicy.Deny, false, 1, 0, "operation_denied"},
		{"still asks", toolpolicy.Ask, toolpolicy.Ask, false, 1, 0, "operation_blocked"},
		{"unattended", toolpolicy.Ask, toolpolicy.Allow, true, 0, 0, "operation_blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, reviews, checks int
			var fingerprint [32]byte
			tool := &coreTool{info: fantasy.ToolInfo{Name: "probe"}, handler: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				calls++
				return fantasy.NewTextResponse("ok"), nil
			}}
			ctx := SetToolsAllowed(t.Context(), []string{"probe"})
			ctx = context.WithValue(ctx, UnattendedKey, tc.unattended)
			ctx = WithOperationPolicy(ctx, OperationPolicy{
				Rules: func(approved bool) toolpolicy.Evaluator {
					return operationRule(func(op toolpolicy.Operation) toolpolicy.Decision {
						checks++
						if approved {
							if op.Fingerprint() != fingerprint || reviews != 1 {
								t.Fatal("wrong approval binding")
							}
							return tc.second
						}
						fingerprint = op.Fingerprint()
						return tc.first
					})
				},
				Approve: func(_ context.Context, op toolpolicy.Operation) (bool, error) {
					reviews++
					if fingerprint != op.Fingerprint() {
						t.Fatal("wrong review target")
					}
					return true, nil
				},
			})
			resp, err := tool.Run(ctx, fantasy.ToolCall{Name: "probe", Input: `{}`})
			if err != nil || resp.IsError != (tc.wantCalls == 0) || calls != tc.wantCalls || reviews != tc.wantReviews || checks != 1+tc.wantReviews || !strings.Contains(resp.Content, tc.wantReason) {
				t.Fatalf("response=%+v err=%v checks=%d reviews=%d calls=%d", resp, err, checks, reviews, calls)
			}
		})
	}
}

func TestCoreToolRejectsOperationDrift(t *testing.T) {
	calls := 0
	tool := &coreTool{
		info:           fantasy.ToolInfo{Name: "probe"},
		workspaceScope: workspaceReadEnforcedScope(),
		handler: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			calls++
			return fantasy.NewTextResponse("ok"), nil
		},
	}
	ctx := SetToolsAllowed(t.Context(), []string{"probe"})
	ctx = WithOperationPolicy(ctx, OperationPolicy{
		Rules: func(bool) toolpolicy.Evaluator {
			// Simulate a descriptor change after taking the snapshot.
			tool.workspaceScope = workspaceReadWriteEnforcedScope()
			return operationRule(func(op toolpolicy.Operation) toolpolicy.Decision {
				if op.Scope().Effects.Write {
					t.Fatal("expected the original read-only snapshot")
				}
				return toolpolicy.Allow
			})
		},
	})
	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"file_path":"target"}`})
	if err != nil || !resp.IsError || !strings.Contains(resp.Content, "operation_changed") || calls != 0 {
		t.Fatalf("response=%+v err=%v calls=%d", resp, err, calls)
	}
}

func TestCoreToolUnresolvedWorkspaceResources(t *testing.T) {
	for _, input := range []string{`{"artifact_ref":"source"}`, `{"items":[{"file_path":"a"},{"file_path":"b"}]}`} {
		tool := newViewTool()
		calls := 0
		tool.handler = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			calls++
			return fantasy.NewTextResponse("ok"), nil
		}
		ctx := SetToolsAllowed(t.Context(), []string{"view"})
		ctx = WithOperationPolicy(ctx, OperationPolicy{Rules: func(bool) toolpolicy.Evaluator {
			return operationRule(func(op toolpolicy.Operation) toolpolicy.Decision {
				if effects := op.Scope().Effects; effects.Read && effects.Unknown {
					return toolpolicy.Deny
				}
				return toolpolicy.Allow
			})
		}})
		resp, err := tool.Run(ctx, fantasy.ToolCall{Name: "view", Input: input})
		if err != nil || !resp.IsError || !strings.Contains(resp.Content, "operation_denied") || calls != 0 {
			t.Fatalf("input=%s response=%+v err=%v calls=%d", input, resp, err, calls)
		}
	}
}

func TestCoreToolRejectsFoldedParameter(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		wantCalls   int
	}{
		{"exact", `{"file_path":"allowed","content":"x"}`, 1},
		{"unrelated extra key", `{"file_path":"allowed","content":"x","note":"y"}`, 1},
		{"folded target", `{"file_path":"allowed","content":"x","FILE_PATH":"other"}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx := SetToolsAllowed(t.Context(), []string{"write"})
			ctx = context.WithValue(ctx, AgentAllowedPathsKey, []string{dir})
			checks := 0
			ctx = WithOperationPolicy(ctx, OperationPolicy{Rules: func(bool) toolpolicy.Evaluator {
				return operationRule(func(toolpolicy.Operation) toolpolicy.Decision {
					checks++
					return toolpolicy.Allow
				})
			}})
			resp, err := NewWriteTool(WithWorkDir(dir)).Run(ctx, fantasy.ToolCall{Name: "write", Input: tc.input})
			entries, readErr := os.ReadDir(dir)
			if err != nil || readErr != nil || checks != tc.wantCalls || len(entries) != tc.wantCalls || resp.IsError != (tc.wantCalls == 0) ||
				resp.IsError && !strings.Contains(resp.Content, "operation_invalid_input") {
				t.Fatalf("response=%+v err=%v read=%v checks=%d files=%v", resp, err, readErr, checks, entries)
			}
		})
	}
}

func TestOperationScopeCommandEffects(t *testing.T) {
	for _, tc := range []struct {
		tool          fantasy.AgentTool
		execute, send bool
	}{
		{NewBashTool(), true, false},
		{NewWaitForTool(), true, false},
		{NewSshTool(), true, true},
		{NewScpTool(), false, true},
	} {
		effects := operationScope(t.Context(), tc.tool, "", nil).Effects
		if !effects.Unknown || effects.Execute != tc.execute || effects.Send != tc.send {
			t.Errorf("%s effects %+v", tc.tool.Info().Name, effects)
		}
	}
}

func TestCoreGuardOperationDecision(t *testing.T) {
	for _, tc := range []struct {
		name            string
		reviewErr       error
		refused, failed int
	}{
		{"refused", nil, 1, 0}, {"unavailable", context.DeadlineExceeded, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refused, failed, calls int
			tool := &coreTool{info: fantasy.ToolInfo{Name: "probe"}, guardReviewer: func(context.Context, string, string, []string) (bool, string, error) {
				return false, "denied", tc.reviewErr
			}, handler: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				calls++
				return fantasy.ToolResponse{}, nil
			}}
			ctx := SetToolsAllowed(t.Context(), []string{"probe"})
			ctx = context.WithValue(ctx, GuardRulesKey, []string{"review"})
			ctx = WithOperationPolicy(ctx, OperationPolicy{Version: "v1", Rules: func(bool) toolpolicy.Evaluator {
				return operationRule(func(toolpolicy.Operation) toolpolicy.Decision { return toolpolicy.Allow })
			}})
			ctx = WithOperationLookup(ctx, func(context.Context, toolpolicy.Operation) (OperationAccess, string) {
				return OperationAccess{Refuse: func(human bool) error {
					if human {
						t.Fatal("guard is not human approval")
					}
					refused++
					return nil
				}, Failure: func() error { failed++; return nil }}, ""
			})
			resp, err := tool.Run(ctx, fantasy.ToolCall{Name: "probe", Input: "{}"})
			if err != nil || !resp.IsError || calls != 0 || refused != tc.refused || failed != tc.failed {
				t.Fatalf("resp=%+v err=%v calls=%d refused=%d failed=%d", resp, err, calls, refused, failed)
			}
		})
	}
}
