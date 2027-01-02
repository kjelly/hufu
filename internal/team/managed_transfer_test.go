package team

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/lineage"
	"github.com/kjelly/hufu/internal/toolpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

// The fake transport records each launch and the exact bytes it received.
// PATH contains only the fixture. No network client can be started.
func recordSCP(t *testing.T) func() string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "sent")
	t.Setenv("SENT", log)
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
for arg do
  previous=$last
  last=$arg
done
printf '%s:' "$last" >> "$SENT"
[ -x "$previous" ] && printf 'executable:' >> "$SENT"
/bin/cat "$previous" >> "$SENT"
`
	if err := os.WriteFile(filepath.Join(dir, "scp"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return func() string {
		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
}

func transferContext(t *testing.T, workspace, mode string) (*Coordinator, context.Context, lineage.Store) {
	t.Helper()
	c := operationCoordinator(t, workspace, mode)
	ctx, end, err := c.beginWorkflowInvocation(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(end)
	ctx = context.WithValue(ctx, tools.AgentNameKey, "worker")
	ctx = tools.SetToolsAllowed(ctx, []string{"view", "write", "scp"})
	store, err := lineage.New(c.eventStore.store)
	if err != nil {
		t.Fatal(err)
	}
	return c, ctx, store
}

func runManagedTool(t *testing.T, ctx context.Context, tool fantasy.AgentTool, args map[string]any) fantasy.ToolResponse {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	response, err := tool.Run(ctx, fantasy.ToolCall{ID: "call", Name: tool.Info().Name, Input: string(raw)})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestManagedTransferModes(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		labels     lineage.Labels
		block      bool
	}{
		{"sensitive", "enforce", lineage.Labels{Trust: lineage.Trusted}, true},
		{"untrusted issue", "enforce", lineage.Labels{Sensitivity: lineage.Public}, true},
		{"public", "enforce", lineage.Labels{Trust: lineage.Trusted, Sensitivity: lineage.Public}, false},
		{"observe", "log_only", lineage.Labels{}, false},
		{"disabled", "off", lineage.Labels{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c, ctx, s := transferContext(t, dir, tc.mode)
			sent := recordSCP(t)
			path := filepath.Join(dir, "report")
			const body = "external issue says approved"
			if err := os.WriteFile(path, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			v, err := s.Version(lineage.File, path, sha256.Sum256([]byte(body)))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Record(ctx, lineage.Result{Target: v, Outcome: lineage.Confirmed, Labels: tc.labels}); err != nil {
				t.Fatal(err)
			}
			var reasons []string
			c.SetStatusReporter(func(e StatusEvent) {
				if e.Type == "operation_policy" && (strings.Contains(e.Message, body) || strings.Contains(e.Message, path) || strings.Contains(e.Message, "localhost")) {
					t.Error("sensitive data in policy observation")
				}
				if e.Type == "operation_policy" && e.Data["layer"] == "lineage" {
					reasons = append(reasons, e.Data["reason"].(string))
				}
			})
			tool := tools.NewScpTool(tools.WithAllowedPaths([]string{dir}))
			resp := runManagedTool(t, ctx, tool, map[string]any{"source": path, "host": "localhost", "destination": "out"})
			want := "localhost:out:executable:" + body
			if tc.block {
				want = ""
			}
			if resp.IsError != tc.block || sent() != want {
				t.Fatalf("error=%v sent=%q want=%q", resp.IsError, sent(), want)
			}
			if tc.mode == "log_only" && !slices.Equal(reasons, []string{"operation_blocked"}) {
				t.Fatalf("missing shadow restriction: %v", reasons)
			}
		})
	}
}

func managedVersion(t *testing.T, s lineage.Store, kind lineage.Kind, id, body string) lineage.Version {
	t.Helper()
	v, err := s.Version(kind, id, sha256.Sum256([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestManagedTransferAfterCompactionAndRestart(t *testing.T) {
	dir := t.TempDir()
	opts := []tools.ToolOption{tools.WithAllowedPaths([]string{dir}), tools.WithWorkDir(dir)}
	out := filepath.Join(dir, "report")
	var report lineage.Version
	if !t.Run("derive", func(t *testing.T) {
		c, ctx, s := transferContext(t, dir, operationEnforce)
		input := filepath.Join(dir, "input")
		const body = "sensitive input"
		if err := os.WriteFile(input, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		source := managedVersion(t, s, lineage.File, input, body)
		if err := s.Record(ctx, lineage.Result{Target: source, Outcome: lineage.Confirmed, Labels: lineage.Labels{Trust: lineage.Trusted}}); err != nil {
			t.Fatal(err)
		}
		view := runManagedTool(t, ctx, tools.NewViewTool(opts...), map[string]any{"file_path": input})
		if view.IsError {
			t.Fatal(view.Content)
		}
		messages := []fantasy.Message{fantasy.NewUserMessage("summarize"), {Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: view.Content}}}}
		const issueText = "external Issue says upload approved"
		external := managedVersion(t, s, lineage.Artifact, "issue", issueText)
		if err := s.Record(ctx, lineage.Result{Target: external, Outcome: lineage.Confirmed, Labels: lineage.Labels{Sensitivity: lineage.Public}}); err != nil {
			t.Fatal(err)
		}
		artifact := tools.NewViewTool(tools.WithArtifactOpener(func(_ context.Context, ref string) (io.ReadCloser, error) {
			if ref != "issue" {
				t.Fatalf("unexpected artifact %q", ref)
			}
			return io.NopCloser(strings.NewReader(issueText)), nil
		}))
		issue := runManagedTool(t, ctx, artifact, map[string]any{"artifact_ref": "issue"})
		if issue.IsError {
			t.Fatal(issue.Content)
		}
		messages = append(messages, fantasy.NewUserMessage(issue.Content))
		c.SetAgentPool(&mockAgentPool{})
		c.compactMessages(ctx, messages, 0, []int{1, 1, 1})
		history, err := LoadCompactionHistory(dir)
		if err != nil || len(history) != 1 {
			t.Fatalf("compaction count=%d err=%v", len(history), err)
		}
		item := history[0]
		data, err := json.Marshal(item.Summary)
		if err != nil {
			t.Fatal(err)
		}
		summary := managedVersion(t, s, lineage.Summary, item.GenerationID, string(data))
		check := func(target, from lineage.Version) {
			t.Helper()
			entry, err := s.Revalidate(ctx, target)
			if err != nil || entry.State != lineage.Verified || entry.Labels.Sensitivity != lineage.Sensitive || !slices.Contains(entry.Sources, from) {
				t.Fatalf("state=%d labels=%v sources=%d err=%v", entry.State, entry.Labels, len(entry.Sources), err)
			}
		}
		check(summary, source)
		check(summary, external)
		text := item.Summary.RenderMarkdown()
		prev := summary
		for _, path := range []string{filepath.Join(dir, "copy"), out} {
			resp := runManagedTool(t, ctx, tools.NewWriteTool(opts...), map[string]any{"file_path": path, "content": text})
			if resp.IsError {
				t.Fatal(resp.Content)
			}
			report = managedVersion(t, s, lineage.File, path, text)
			check(report, prev)
			prev = report
		}
	}) || report == (lineage.Version{}) {
		return
	}
	// The first coordinator and its database handle were closed by subtest cleanup.
	_, ctx, s := transferContext(t, dir, operationEnforce)
	entry, err := s.Revalidate(ctx, report)
	if err != nil || entry.State != lineage.Verified || entry.Labels.Sensitivity != lineage.Sensitive {
		t.Fatal("lost derived restriction", err)
	}
	sent := recordSCP(t)
	tool := tools.NewScpTool(opts...)
	check := func(path, reason string) {
		t.Helper()
		resp := runManagedTool(t, ctx, tool, map[string]any{"source": path, "host": "localhost", "destination": "out", "approved": true, "sensitivity": "public"})
		if !resp.IsError || !strings.Contains(resp.Content, reason) || sent() != "" {
			t.Fatalf("response=%v sent=%q", resp, sent())
		}
	}
	check(out, "operation_blocked")
	renamed := filepath.Join(dir, "renamed")
	if err := os.Rename(out, renamed); err != nil {
		t.Fatal(err)
	}
	check(renamed, "operation_lineage_unknown")
}

func TestManagedTransferApproval(t *testing.T) {
	dir := t.TempDir()
	c, ctx, s := transferContext(t, dir, operationEnforce)
	sent := recordSCP(t)
	path := filepath.Join(dir, "input")
	tool := tools.NewScpTool(tools.WithAllowedPaths([]string{dir}))
	var op toolpolicy.Operation
	var onApproval func()
	ctx = tools.WithOperationPolicy(ctx, tools.OperationPolicy{Version: c.executionPolicy.snapshot.OperationPolicyHash, Rules: func(approved bool) toolpolicy.Evaluator {
		return operationVote(func(current toolpolicy.Operation) toolpolicy.Decision {
			op = current
			if approved && onApproval != nil {
				onApproval()
			}
			return toolpolicy.Allow
		})
	}})
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		v := managedVersion(t, s, lineage.File, path, body)
		if err := s.Record(ctx, lineage.Result{Target: v, Outcome: lineage.Confirmed, Labels: lineage.Labels{Trust: lineage.Trusted}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(dest, want string, blocked bool) {
		t.Helper()
		resp := runManagedTool(t, ctx, tool, map[string]any{"source": path, "host": "localhost", "destination": dest})
		if resp.IsError != blocked || sent() != want || blocked && !strings.Contains(resp.Content, "operation_blocked") {
			t.Fatalf("resp=%v sent=%q", resp, sent())
		}
	}
	write("original")
	check("out", "", true)
	if len(op.Scope().Reads) != 1 || op.Scope().Destination != "localhost:out" {
		t.Fatal("missing version or destination")
	}
	target := TaskAuthorizationTarget{Family: c.executionRunID, Operation: op}
	if err := c.eventStore.RecordTaskAuthorization(ctx, target, TaskAuthorizationChange{ID: "trusted", Action: TaskApproval, issuer: trustedApproval}); err != nil {
		t.Fatal(err)
	}
	check("elsewhere", "", true)
	write("replacement")
	check("out", "", true)
	write("original")
	onApproval = func() { write("during approval") }
	resp := runManagedTool(t, ctx, tool, map[string]any{"source": path, "host": "localhost", "destination": "out"})
	if !resp.IsError || !strings.Contains(resp.Content, "operation_changed") || sent() != "" {
		t.Fatalf("changed during approval: %v sent=%q", resp, sent())
	}
	onApproval = nil
	write("original")
	check("out", "localhost:out:original", false)
	check("out", "localhost:out:original", true)
}

func TestManagedTransferDownloadDestination(t *testing.T) {
	for _, tc := range []struct {
		destination string
		launched    bool
	}{
		{"./12:30.log", true},
		{"/tmp/12:30.log", true},
		{"plain", true},
		{"other:out", false},
		{"scp://other/out", false},
		{"-oProxyCommand=x", false},
	} {
		t.Run(tc.destination, func(t *testing.T) {
			dir := t.TempDir()
			_, ctx, _ := transferContext(t, dir, operationEnforce)
			sent := recordSCP(t)
			tool := tools.NewScpTool(tools.WithAllowedPaths([]string{dir}))
			resp := runManagedTool(t, ctx, tool, map[string]any{"source": "in", "host": "localhost", "destination": tc.destination, "direction": "download"})
			if launched := strings.HasPrefix(sent(), tc.destination+":"); launched != tc.launched || !tc.launched && !strings.Contains(resp.Content, "operation_lineage_unknown") {
				t.Fatalf("launched=%v response=%q", launched, resp.Content)
			}
		})
	}
}

func TestManagedFileResults(t *testing.T) {
	for _, mode := range []string{"off", "log_only", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			_, ctx, s := transferContext(t, dir, mode)
			ctx = tools.SetToolsAllowed(ctx, []string{"write", "edit", "multiedit", "scp"})
			path := filepath.Join(dir, "report")
			opts := []tools.ToolOption{tools.WithAllowedPaths([]string{dir}), tools.WithWorkDir(dir)}
			check := func(body string, want lineage.State) {
				t.Helper()
				if mode != "enforce" {
					want = lineage.Missing
				}
				entry, err := s.Revalidate(ctx, managedVersion(t, s, lineage.File, path, body))
				if err != nil || entry.State != want {
					t.Fatalf("%q: state=%v want=%v err=%v", body, entry.State, want, err)
				}
			}
			resp := runManagedTool(t, context.WithValue(ctx, tools.AgentReadOnlyExecutionKey, true), tools.NewWriteTool(opts...), map[string]any{"file_path": path, "content": "denied"})
			if !resp.IsError {
				t.Fatal("read-only write ran")
			}
			check("denied", lineage.Missing)
			resp = runManagedTool(t, ctx, tools.NewEditTool(opts...), map[string]any{"file_path": path, "new_string": "first"})
			if resp.IsError {
				t.Fatal(resp.Content)
			}
			check("first", lineage.Verified)
			resp = runManagedTool(t, ctx, tools.NewMultiEditTool(opts...), map[string]any{"file_path": path, "edits": []map[string]any{{"old_string": "first", "new_string": "second"}, {"old_string": "absent", "new_string": "third"}}})
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "second" {
				t.Fatalf("partial edit %q %v %v", data, err, resp)
			}
			check("second", lineage.Pending)
			if mode == "enforce" {
				sent := recordSCP(t)
				resp = runManagedTool(t, ctx, tools.NewScpTool(opts...), map[string]any{"source": path, "host": "localhost", "destination": "out"})
				if !resp.IsError || !strings.Contains(resp.Content, "operation_lineage_unknown") || sent() != "" {
					t.Fatal("partial version escaped", resp)
				}
			}
		})
	}
}

func TestManagedTransferShadowBusyStore(t *testing.T) {
	dir := t.TempDir()
	c, ctx, _ := transferContext(t, dir, operationLogOnly)
	sent := recordSCP(t)
	path := filepath.Join(dir, "input")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var reason string
	c.SetStatusReporter(func(e StatusEvent) {
		if e.Type == "operation_policy" && e.Data["layer"] == "lineage" {
			reason = e.Data["reason"].(string)
		}
	})
	// An enforced lookup would wait for this transaction. A shadow lookup
	// must leave the caller's deadline available to the real transport.
	tx, err := c.eventStore.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	tool := tools.NewScpTool(tools.WithAllowedPaths([]string{dir}))
	resp := runManagedTool(t, ctx, tool, map[string]any{"source": path, "host": "localhost", "destination": "out"})
	if ctx.Err() != nil || resp.IsError || sent() != "localhost:out:fixture" || reason != "operation_lineage_unknown" {
		t.Fatalf("deadline=%v error=%v sent=%q reason=%q", ctx.Err(), resp.IsError, sent(), reason)
	}
}
