package mcp

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// redirectingMCPServer serves a real streamable MCP server and, once
// redirect is set, answers every request with a redirect to target instead.
type redirectingMCPServer struct {
	*httptest.Server
	redirect atomic.Pointer[string]
}

func newRedirectingMCPServer(t *testing.T, tools map[string]func(mcp.CallToolRequest) *mcp.CallToolResult) *redirectingMCPServer {
	t.Helper()
	inner := server.NewStreamableHTTPServer(newRuntimeTestServer(t, tools).server)
	front := &redirectingMCPServer{}
	front.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if target := front.redirect.Load(); target != nil {
			http.Redirect(w, r, *target, http.StatusTemporaryRedirect)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	return front
}

// TestRemoteServerRejectsCrossOriginRedirect covers GO-2026-6911: a remote
// MCP server must not be able to forward the client's requests, and the
// credentials they carry, to a second origin.
func TestRemoteServerRejectsCrossOriginRedirect(t *testing.T) {
	tools := map[string]func(mcp.CallToolRequest) *mcp.CallToolResult{"echo": textResult("ok")}
	tests := []struct {
		name string
		// redirectBeforeLoad redirects from the first request; otherwise the
		// server redirects only after a successful initialization.
		redirectBeforeLoad bool
	}{
		{name: "redirect during initialization", redirectBeforeLoad: true},
		{name: "redirect during a tool call"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var secondOriginRequests atomic.Int64
			second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				secondOriginRequests.Add(1)
			}))
			t.Cleanup(second.Close)
			first := newRedirectingMCPServer(t, tools)
			if tt.redirectBeforeLoad {
				first.redirect.Store(&second.URL)
			}

			manager := NewMCPToolManager("", "")
			t.Cleanup(func() { _ = manager.Close() })
			err := manager.LoadTools(t.Context(), map[string]MCPServerConfig{"remote": {Type: "remote", URL: first.URL}})
			if tt.redirectBeforeLoad {
				if err == nil {
					t.Fatal("LoadTools succeeded against a server redirecting to another origin")
				}
			} else {
				if err != nil {
					t.Fatalf("LoadTools: %v", err)
				}
				if got := descriptorNames(manager.SnapshotToolDescriptors()); !slices.Equal(got, []string{"remote__echo"}) {
					t.Fatalf("descriptors = %v, want the remote tool", got)
				}
				first.redirect.Store(&second.URL)
				tool, ok := manager.toolMap["remote__echo"]
				if !ok {
					t.Fatal("remote__echo is not registered")
				}
				if out, isErr, execErr := manager.ExecuteTool(t.Context(), tool.Name, `{}`); execErr == nil && !isErr {
					t.Fatalf("tool call followed a cross-origin redirect: output %q", out)
				}
			}
			if got := secondOriginRequests.Load(); got != 0 {
				t.Fatalf("second origin received %d requests, want 0", got)
			}
		})
	}
}

// TestRemoteServerSameOriginInitializationAndToolCall is the control for the
// redirect test: an ordinary remote server still initializes and serves calls.
func TestRemoteServerSameOriginInitializationAndToolCall(t *testing.T) {
	first := newRedirectingMCPServer(t, map[string]func(mcp.CallToolRequest) *mcp.CallToolResult{"echo": textResult("pong")})
	manager := NewMCPToolManager("", "")
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.LoadTools(t.Context(), map[string]MCPServerConfig{"remote": {Type: "remote", URL: first.URL}}); err != nil {
		t.Fatalf("LoadTools: %v", err)
	}
	out, isErr, err := manager.ExecuteTool(t.Context(), "remote__echo", `{}`)
	if err != nil || isErr || !strings.Contains(out, "pong") {
		t.Fatalf("ExecuteTool output=%q isError=%v err=%v, want pong", out, isErr, err)
	}
}
