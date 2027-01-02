package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/workspace/versionstore"
)

func isolatedPhaseFixture(t *testing.T) (*Coordinator, []isolatedPhaseMember) {
	t.Helper()
	c := newTestCoordinator(t)
	c.session.Scope = WorkspaceScope{Managed: true, SubjectRoot: t.TempDir(), ControlRoot: t.TempDir()}
	c.session.WorkspaceVersion = WorkspaceVersionContext{Mode: versionstore.ModeObserve, WorkspaceID: "phase-test", StateDir: t.TempDir(), SubjectRoot: c.session.Scope.SubjectRoot, ControlRoot: c.session.Scope.ControlRoot}
	writeFixtureFile(t, c.session.Scope.SubjectRoot, "file", "base")
	c.session.Config.WorkerWorkspace = &agent.WorkerWorkspaceSpec{Mode: agent.WorkerWorkspaceIsolated, Integrate: integrateOnPhaseVerified}
	registry := NewExecutionRegistry()
	if err := registerLLMExecutionBackend(registry, "ollama", &agent.ProviderManager{}, NewHufuLocalSubagentProvider(c), c.AdmitExecutionPolicy); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(fakeExecutionBackend{name: "external", kind: execution.BackendKindAgent}); err != nil {
		t.Fatal(err)
	}
	c.SetExecutionRegistry(registry)
	var group []isolatedPhaseMember
	for _, id := range []string{"writer", "reader"} {
		def := testWorkerDef()
		def.Name = id
		def.Tools = "view"
		item := &TodoItem{ID: id, Agent: id, Phase: PhaseExecute, ContractID: id, ContractHash: "hash", DependsOn: []string{"previous"}, ExecutionTarget: execution.ExecutionTarget{Backend: "ollama", Model: "test"}, SideEffect: SideEffectNone}
		surface := []fantasy.AgentTool{tools.NewViewTool()}
		if id == "writer" {
			def.Tools += ",write"
			item.SideEffect = SideEffectWorkspaceWrite
			surface = append(surface, tools.NewWriteTool())
		}
		c.session.Agents[id] = def
		names := agentToolNames(surface)
		group = append(group, isolatedPhaseMember{item: item, resolved: ResolvedWorkerTools{Tools: surface, Names: names, AuthorizedNames: names}})
	}
	return c, group
}

func TestIsolatedPhaseAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Coordinator, []isolatedPhaseMember)
	}{
		{"shared", func(c *Coordinator, _ []isolatedPhaseMember) { c.session.Config.WorkerWorkspace = nil }},
		{"on verified", func(c *Coordinator, _ []isolatedPhaseMember) { c.session.Config.WorkerWorkspace = isolatedSpec() }},
		{"unmanaged", func(c *Coordinator, _ []isolatedPhaseMember) { c.session.Scope.Managed = false }},
		{"overlap", func(c *Coordinator, _ []isolatedPhaseMember) {
			c.session.Scope.ControlRoot = c.session.Scope.SubjectRoot
		}},
		{"shell", func(c *Coordinator, _ []isolatedPhaseMember) { c.session.Agents["writer"].Tools += ",bash" }},
		{"terminal", func(_ *Coordinator, g []isolatedPhaseMember) {
			g[0].resolved.AuthorizedNames = append(g[0].resolved.AuthorizedNames, "terminal_start")
		}},
		{"MCP", func(_ *Coordinator, g []isolatedPhaseMember) {
			g[1].resolved.DynamicTargets = []DynamicToolTarget{{Name: "view"}}
		}},
		{"external", func(_ *Coordinator, g []isolatedPhaseMember) { g[0].item.ExecutionTarget.Backend = "external" }},
		{"unknown", func(_ *Coordinator, g []isolatedPhaseMember) { g[0].item.ExecutionTarget.Backend = "unknown" }},
		{"reader write", func(_ *Coordinator, g []isolatedPhaseMember) { g[1].resolved = g[0].resolved }},
		{"missing tools", func(_ *Coordinator, g []isolatedPhaseMember) { g[0].resolved = ResolvedWorkerTools{} }},
		{"missing contract", func(_ *Coordinator, g []isolatedPhaseMember) { g[0].item.ContractHash = "" }},
		{"wrong phase", func(_ *Coordinator, g []isolatedPhaseMember) { g[1].item.Phase = PhaseAudit }},
		{"duplicate", func(_ *Coordinator, g []isolatedPhaseMember) { g[1] = g[0] }},
		{"action", func(_ *Coordinator, g []isolatedPhaseMember) { g[0].item.Action = &Action{} }},
		{"browser", func(_ *Coordinator, g []isolatedPhaseMember) { g[1].item.SideEffect = SideEffectBrowserInteraction }},
		{"managed symlink", func(c *Coordinator, _ []isolatedPhaseMember) {
			if err := os.Symlink("file", filepath.Join(c.session.Scope.SubjectRoot, "link")); err != nil {
				t.Fatal(err)
			}
		}},
		{"nested repository", func(c *Coordinator, _ []isolatedPhaseMember) {
			nested := filepath.Join(c.session.Scope.SubjectRoot, "nested")
			for _, dir := range []string{c.session.Scope.SubjectRoot, nested} {
				if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
					t.Fatalf("git init: %v\n%s", err, out)
				}
			}
			writeFixtureFile(t, nested, "file", "nested")
		}},
		{"stale baseline", func(_ *Coordinator, g []isolatedPhaseMember) {
			b := &WorkItemBinding{WorkItemID: "item", OwnershipMode: WorkItemOwnershipWriter, ContractID: g[0].item.ContractID, ContractHash: g[0].item.ContractHash, BaselineDigest: "stale"}
			b.Digest = workItemBindingDigest(b)
			g[0].item.WorkItem = b
		}},
		{"fanout", func(_ *Coordinator, g []isolatedPhaseMember) { g[0].item.ModelTopology = []string{"a", "b"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, g := isolatedPhaseFixture(t)
			tc.change(c, g)
			if s, err := c.freezeIsolatedPhase(t.Context(), PhaseExecute, g); err == nil || s != nil {
				t.Fatal("unsupported group admitted")
			}
		})
	}
}

func TestIsolatedPhaseSnapshot(t *testing.T) {
	c, g := isolatedPhaseFixture(t)
	if err := validateTeamWorkerWorkspaces(c.session); err == nil {
		t.Fatal("public loader accepted phase policy")
	}
	s, err := c.freezeIsolatedPhase(t.Context(), PhaseExecute, g)
	if err != nil {
		t.Fatal(err)
	}
	g[0].item.DependsOn[0] = "new"
	g[0].item.ContractHash = "new"
	g[0].resolved.Names[0] = "bash"
	g[1] = g[0]
	c.session.Config.WorkerWorkspace.Integrate = "new"
	frozen := s.members["writer"]
	if frozen.item.DependsOn[0] != "previous" || frozen.item.ContractHash != "hash" || frozen.resolved.Names[0] != "view" || s.policy.Integrate != integrateOnPhaseVerified || s.members["reader"].item == nil || s.phase != PhaseExecute {
		t.Fatal("phase retained mutable inputs")
	}
	prepare := func(id string) *PreparedExecutionWorld {
		w, err := NewIsolatedCopyExecutionWorld().Prepare(t.Context(), ExecutionWorldSpec{RunID: s.runID, TaskID: id, Attempt: 1, OccurrenceAttempt: 1, Root: s.subject, ControlWorkspace: s.control})
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	writer, reader := prepare("writer"), prepare("reader")
	if _, err := s.bindWorld(t.Context(), "reader", writer); err == nil {
		t.Fatal("reader bound to writer")
	}
	ctx := context.WithValue(t.Context(), tools.AgentToolsAllowedKey, []string{"write", "view"})
	wc, err := s.bindWorld(ctx, "writer", writer)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := s.bindWorld(ctx, "reader", reader)
	if err != nil {
		t.Fatal(err)
	}
	write := func(ctx context.Context, path string, deny bool) {
		t.Helper()
		root := writer.Root
		if ctx == rc {
			root = reader.Root
		}
		resp, err := tools.NewWriteTool(tools.WithWorkDir(root)).Run(ctx, fantasy.ToolCall{Name: "write", Input: fmt.Sprintf(`{"file_path":%q,"content":"changed"}`, path)})
		if err != nil || resp.IsError != deny {
			t.Fatalf("write %q: %v, %s", path, err, resp.Content)
		}
	}
	write(wc, "file", false)
	write(rc, "file", true)
	write(wc, "../escape", true)
	write(wc, filepath.Join(reader.Root, "file"), true)
	write(wc, filepath.Join(s.subject, "file"), true)
	if err := os.Symlink(reader.Root, filepath.Join(writer.Root, "link")); err != nil {
		t.Fatal(err)
	}
	write(wc, "link/file", true)
	if readFixtureFile(t, writer.Root, "file") != "changed" || readFixtureFile(t, s.subject, "file") != "base" || readFixtureFile(t, reader.Root, "file") != "base" {
		t.Fatal("write isolation failed")
	}
	writeFixtureFile(t, s.subject, "file", "external")
	if _, err := s.bindWorld(t.Context(), "reader", reader); err == nil {
		t.Fatal("canonical drift accepted")
	}
	view := tools.NewViewTool(tools.WithWorkDir(reader.Root))
	for _, path := range []string{"file", filepath.Join(writer.Root, "file"), filepath.Join(s.subject, "file")} {
		resp, err := view.Run(rc, fantasy.ToolCall{Name: "view", Input: fmt.Sprintf(`{"file_path":%q}`, path)})
		if err != nil || resp.IsError != (path != "file") || path == "file" && !strings.Contains(resp.Content, "base") {
			t.Fatalf("view %q: %v %s", path, err, resp.Content)
		}
	}
	if readFixtureFile(t, reader.Root, "file") != "base" {
		t.Fatal("reader followed canonical drift")
	}
}
