//go:build linux || darwin

package tools

import (
	"context"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/hooks"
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
