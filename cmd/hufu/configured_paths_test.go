package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
)

func TestConfiguredWorkspaceAndGrants(t *testing.T) {
	root := setupDryRunProject(t, "allowed-paths: [$UNUSED]\nrestricted-path: $UNUSED\n", `allowed-paths: ["${GRANT}/global", "~/data"]
restricted-path: "$GRANT/bin"
profiles:
  unused:
    workspace: "$UNUSED"
  exact:
    workspace: "$GRANT/work space"
    allow-path: ['$GRANT/a,~/b', '"c,d",$$LITERAL']
    model: '$GRANT'
  parent:
    workspace-root: "~/work"
    allow-path: "$GRANT/c,relative"
  override:
    workspace: "$UNUSED"
    allow-path: ["$UNUSED"]
`)
	grant := filepath.Join(root, "dir,$NESTED")
	t.Setenv("GRANT", grant)
	t.Setenv("NESTED", "wrong")
	t.Setenv("UNUSED", "")
	home := os.Getenv("HOME")
	for _, tc := range []struct {
		name      string
		args      []string
		workspace string
		paths     []string
	}{
		{"exact", nil, filepath.Join(grant, "work space"), []string{grant + "/a", home + "/b", "c,d", "$LITERAL"}},
		{"parent", nil, home + "/work/sample", []string{grant + "/c", "relative"}},
		{"override", []string{"--workspace", "./cli", "--allow-path", "x,y", "--allow-path", "z"}, filepath.Join(root, "project", "cli"), []string{"x", "y", "z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := resolveProfileCommand(t, tc.name, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			opts = resolved
			opts.dryRun = true
			if !slices.Equal(opts.allowPaths, tc.paths) {
				t.Fatalf("allow paths %q, want %q", opts.allowPaths, tc.paths)
			}
			if tc.name == "exact" && opts.modelOverride != "$GRANT" {
				t.Fatal("model expanded")
			}
			session := staticGateSession(t)
			if err := resolveTeamWorkspacePath("sample", session); err != nil {
				t.Fatal(err)
			}
			if session.Workspace != tc.workspace {
				t.Fatalf("workspace %q, want %q", session.Workspace, tc.workspace)
			}
			cfg := config.LoadConfig()
			gate, err := runStartupStaticGate(session, nil, cfg, team.ExecutionProfile{}, false)
			if err != nil {
				t.Fatal(err)
			}
			if gate.RestrictedPath != grant+"/bin" {
				t.Fatalf("restricted path %q", gate.RestrictedPath)
			}
			for _, path := range append(slices.Clone(tc.paths), grant+"/global", home+"/data") {
				abs, err := filepath.Abs(path)
				if err != nil || !slices.Contains(gate.AllowedPaths, abs) {
					t.Fatalf("missing %q from %q", abs, gate.AllowedPaths)
				}
			}
			if !tools.IsPathAllowed(grant+"/global/file", gate.AllowedPaths) || tools.IsPathAllowed(root+"/outside", gate.AllowedPaths) {
				t.Fatal("unexpected authorization")
			}
		})
	}
}

func TestConfiguredPathFailures(t *testing.T) {
	for _, tc := range []struct{ name, project, field string }{
		{"profile list", "profiles:\n  bad:\n    allow-path: ['$PRIVATE/first', '$PRIVATE/$EMPTY']", "--allow-path[2]"},
		{"workspace", "profiles:\n  bad:\n    workspace: '$PRIVATE/$EMPTY'", "--workspace"},
		{"global list", "allowed-paths: [safe, '$PRIVATE/$EMPTY']", "allowed-paths[2]"},
		{"restricted", "restricted-path: '$PRIVATE/$EMPTY'", "restricted-path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDryRunProject(t, "", tc.project)
			t.Setenv("EMPTY", "")
			t.Setenv("PRIVATE", "private-value")
			var err error
			if strings.HasPrefix(tc.project, "profiles:") {
				_, err = resolveProfileCommand(t, "bad")
			} else {
				_, err = runStartupStaticGate(staticGateSession(t), nil, config.LoadConfig(), team.ExecutionProfile{}, false)
			}
			if err == nil || !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), "hufu.yaml") || !strings.Contains(err.Error(), "EMPTY") || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("error missing field/source/variable or leaking value: %v", err)
			}
		})
	}
}

func TestConfiguredPathPolicyResume(t *testing.T) {
	root := setupDryRunProject(t, "", `allowed-paths: ["$GLOBAL"]
restricted-path: "$SHADOWED"
profiles:
  review:
    allow-path: "$PROFILE"
    workspace: "~/work"
`)
	registry := writeProfileFixtureTeam(t, root, "review-preview", profileInputPreviewTeamYAML+`
  workspace: "$SHADOWED"
  allowed-paths: ["$TEAM/$$LITERAL", "~/data"]
  restricted-path: "$BIN"
`)
	t.Setenv("SHADOWED", "")
	keys := []string{"GLOBAL", "TEAM", "PROFILE", "BIN", "WORKER", "WORKER_BIN"}
	for _, key := range keys {
		t.Setenv(key, filepath.Join(root, "private-value", key))
	}
	agentFile := filepath.Join(root, "teams", "review-preview", "analyst.md")
	if err := os.WriteFile(agentFile, []byte("---\nname: analyst\nrole: worker\nallowed-paths: '$WORKER,~/local'\nrestricted-path: '$WORKER_BIN'\n---\nLiteral $WORKER.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(root, "home", "work")
	if err := team.EnsureWorkspaceDirs(workspace); err != nil {
		t.Fatal(err)
	}
	freeze := func() error {
		t.Helper()
		resolved, err := resolveProfileCommand(t, "review", "--dry-run")
		if err != nil {
			t.Fatal(err)
		}
		opts = resolved
		ctx := t.Context()
		saved := team.LoadSession(workspace)
		if saved != nil {
			if err := validateResumeProfile("review-preview", registry, nil); err != nil {
				t.Fatalf("resume preflight: %v", err)
			}
			ctx = context.WithValue(ctx, resumeLaunchPolicyKey{}, saved.ExecutionPolicySnapshot)
		}
		loaded, err := loadTeamByName(ctx, "review-preview", registry, "", "", nil, nil, nil, false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer loaded.Close()
		session := loaded.session
		if session.Workspace != workspace || session.Config.RestrictedPath != os.Getenv("BIN") || !slices.Contains(session.Config.AllowedPaths, os.Getenv("TEAM")+"/$LITERAL") {
			t.Fatal("wrong team paths")
		}
		def := session.Agents["analyst"]
		if def == nil || def.RestrictedPath != os.Getenv("WORKER_BIN") || !slices.Contains(def.AllowedPaths, os.Getenv("WORKER")) || def.System != "Literal $WORKER." {
			t.Fatal("wrong agent paths or expanded prompt")
		}
		if saved == nil {
			saved = team.NewSession()
		}
		loaded.coordinator.SetSessionData(saved)
		return loaded.coordinator.FreezeExecutionPolicyAtStartup()
	}
	if err := freeze(); err != nil {
		t.Fatal(err)
	}
	if err := freeze(); err != nil {
		t.Fatalf("unchanged resume: %v", err)
	}
	frozen := team.LoadSession(workspace).ExecutionPolicySnapshot
	data, err := json.Marshal(frozen)
	if err != nil || strings.Contains(string(data), "private-value") {
		t.Fatal("snapshot leaked expanded path")
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, filepath.Join(root, "changed-private-value"))
			if err := freeze(); err == nil || !strings.Contains(err.Error(), "policy snapshot drift") || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("expected secret-free policy drift, got %v", err)
			}
			if team.LoadSession(workspace).ExecutionPolicySnapshot.ConfigurationHash != frozen.ConfigurationHash {
				t.Fatal("replaced frozen policy")
			}
		})
	}
}

func TestConfiguredPathsPreserveIsolation(t *testing.T) {
	root := setupDryRunProject(t, "", `profiles:
  test:
    allow-path: "$GRANT"
    workspace: "$GRANT/alias"
`)
	grant := filepath.Join(root, "grant")
	project := filepath.Join(root, "project")
	t.Setenv("GRANT", grant)
	if err := os.Mkdir(grant, 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{grant, root} {
		if err := os.WriteFile(filepath.Join(dir, "data"), []byte("fixture file"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(root, filepath.Join(grant, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(project, filepath.Join(grant, "alias")); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveProfileCommand(t, "test", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	opts = resolved
	session := staticGateSession(t)
	if err := resolveTeamWorkspacePath("sample", session); err != nil {
		t.Fatal(err)
	}
	strict := team.ExecutionProfile{RequireWorkspaceIsolation: true}
	if session.Workspace != project || team.ValidateWorkspaceIsolationPaths(session.Workspace, project, session.Dir, "sample", strict) == nil {
		t.Fatal("workspace alias bypassed strict isolation")
	}
	gate, err := runStartupStaticGate(session, nil, config.LoadConfig(), strict, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := tools.SetToolsAllowed(context.WithValue(t.Context(), tools.UnattendedKey, true), []string{"view"})
	view := tools.NewViewTool(tools.WithWorkDir(project), tools.WithAllowedPaths(gate.AllowedPaths))
	for _, tc := range []struct {
		path   string
		denied bool
	}{
		{filepath.Join(grant, "data"), false},
		{filepath.Join(root, "data"), true},
		{filepath.Join(grant, "escape", "data"), true},
	} {
		input, err := json.Marshal(map[string]string{"file_path": tc.path})
		if err != nil {
			t.Fatal(err)
		}
		var deniedByPath bool
		callCtx := context.WithValue(ctx, tools.ToolExecutionDispositionReporterKey, tools.ToolExecutionDispositionReporter(func(d tools.ToolExecutionDisposition) {
			deniedByPath = deniedByPath || d.ReasonCode == "path_out_of_scope" && !d.Executed
		}))
		response, err := view.Run(callCtx, fantasy.ToolCall{ID: "read", Name: "view", Input: string(input)})
		if err != nil || response.IsError != tc.denied || deniedByPath != tc.denied || strings.Contains(response.Content, "fixture file") == tc.denied {
			t.Fatalf("read %q: response %+v, error %v", tc.path, response, err)
		}
	}
}
