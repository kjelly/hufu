package team

import (
	"context"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
)

// memory_query, memory_uses and extra-model leaves must all see the snapshot
// the invocation pinned, both unchanged and after a rejected update.
func TestRuleRevisionPinnedRuleReachesWorkerPaths(t *testing.T) {
	for _, mode := range []agent.WorkerMemoryMode{agent.WorkerMemorySession, agent.WorkerMemoryPersistent} {
		t.Run(string(mode), func(t *testing.T) {
			baseTime := time.Date(2026, 4, 3, 19, 0, 0, 0, time.UTC)
			ctx, workspace, repo, scope, _, rev1 := setupRuleSnapshotFixture(t, baseTime)
			c := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-1", "")
			c.workerMemorySvc = NewWorkerMemoryService(repo, nil)
			c.session.Agents["critic"] = &agent.AgentDef{Name: "critic", Role: "worker", MemoryID: "critic", Memory: agent.WorkerMemoryPolicy{Mode: mode, MaxItems: 5, MaxTokens: 1500}}
			taskID := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "critic", Desc: "run tests"}})[0].ID
			compileSnapshotRequest(t, ctx, c, "run-1", "run tests before commit")

			query := func(text string) string {
				t.Helper()
				toolCtx := context.WithValue(ctx, todoIDKey{}, taskID)
				response, err := (&canonicalMemoryQueryTool{coordinator: c}).Run(toolCtx, fantasy.ToolCall{Input: `{"query":"` + text + `"}`})
				if err != nil || response.IsError {
					t.Fatalf("memory_query %q: %v %s", text, err, response.Content)
				}
				return response.Content
			}
			attribute := func(c *Coordinator) error {
				allowed := map[string]MemoryInjectionItem{rev1.RevisionID: {ContextItemID: rev1.RevisionID}}
				return c.validateMemoryUseRecords(ctx, "critic", []string{rev1.RevisionID}, allowed)
			}
			want := "(id: " + rev1.RevisionID + ")"
			if got := query("PYTEST"); strings.Count(got, want) != 1 {
				t.Fatalf("unchanged rule missing from memory_query: %s", got)
			}
			if got := query("zebra"); strings.Contains(got, want) {
				t.Fatalf("unrelated query returned the rule: %s", got)
			}

			rev2 := appendApprovedRevision(t, ctx, repo, scope, "rule.python-tests", rev1.RevisionID, "verification rule: run tests with unittest before commit", "pr-2", baseTime.Add(-5*time.Minute))
			notice, _, err := c.NotifyRuleRevisionMismatch(ctx)
			if err != nil || notice == nil {
				t.Fatalf("notify = %+v, %v", notice, err)
			}
			if _, err := c.RejectRuleRevisionNotification(ctx, notice.NotificationID, "maintainer", "keep pytest"); err != nil {
				t.Fatal(err)
			}
			if got := query("pytest"); strings.Count(got, want) != 1 {
				t.Fatalf("pinned rule missing from memory_query: %s", got)
			}
			if got := query("unittest verification"); strings.Contains(got, rev2.RevisionID) || strings.Contains(got, "unittest") {
				t.Fatalf("rejected rule returned by memory_query: %s", got)
			}
			if err := attribute(c); err != nil {
				t.Fatalf("pinned rule cannot be attributed: %v", err)
			}

			leaf := cloneCoordinator(c, cloneSession(c.session, t.TempDir()))
			_, compiled, _, _ := compileSnapshotRequest(t, ctx, leaf, "run-1", "run tests before commit")
			if !strings.Contains(compiled.Prompt, "pytest") || strings.Contains(compiled.Prompt, "unittest") {
				t.Fatalf("extra-model leaf drifted:\n%s", compiled.Prompt)
			}

			// A later invocation binds the successor; the old revision is stale again.
			fresh := newRuleSnapshotCoordinator(t, workspace, repo, scope, "run-2", "")
			if _, err := fresh.EnsureInvocationRuleSnapshot(ctx); err != nil {
				t.Fatal(err)
			}
			if err := attribute(fresh); err == nil {
				t.Fatal("superseded unpinned rule was accepted for attribution")
			}
		})
	}
}
