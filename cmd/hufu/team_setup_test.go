package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
	workspacepkg "github.com/kjelly/hufu/internal/workspace"
)

func TestWarmModelProfilesNoNetAllowsLoopbackAndRejectsRemote(t *testing.T) {
	var requests atomic.Int32
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("network listener unavailable in this environment: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/show":
			_, _ = fmt.Fprint(w, `{}`)
		case "/api/ps":
			_, _ = fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()

	for _, endpoint := range []string{
		server.URL + "/v1",
		strings.Replace(server.URL, "127.0.0.1", "localhost", 1) + "/v1",
	} {
		t.Run(endpoint, func(t *testing.T) {
			session := &team.TeamSession{Dir: t.TempDir(), Workspace: t.TempDir(), Config: agent.TeamConfig{Name: "warm-local"}}
			coordinator, err := team.NewCoordinator(session, endpoint, "", nil, nil, team.RoleModels{}, 2, false, false, false, nil, nil, nil, false, "", true, false, nil, false, false)
			if err != nil {
				t.Fatalf("NewCoordinator failed: %v", err)
			}
			coordinator.WarmModelProfiles(t.Context(), []string{"warm-local-model-" + strings.ReplaceAll(endpoint, "://", "-")}, 0)
		})
	}
	if got := requests.Load(); got < 4 {
		t.Fatalf("loopback warm requests = %d, want show/ps for both loopback spellings", got)
	}

	session := &team.TeamSession{Dir: t.TempDir(), Workspace: t.TempDir(), Config: agent.TeamConfig{Name: "warm-remote"}}
	coordinator, err := team.NewCoordinator(session, "https://provider.example/v1", "", nil, nil, team.RoleModels{}, 2, false, false, false, nil, nil, nil, false, "", true, false, nil, false, false)
	if err != nil {
		t.Fatalf("remote NewCoordinator failed: %v", err)
	}
	coordinator.WarmModelProfiles(t.Context(), []string{"warm-remote-model"}, 0)
	if got := requests.Load(); got != 4 {
		t.Fatalf("remote no-net warm reached loopback test server: requests=%d, want unchanged 4", got)
	}
}

func TestLoadTeamCommonAdmitsExecutionPolicyBeforeProviderPreflight(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })
	opts = runOptions{}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()

	workspace := t.TempDir()
	checkpoint := team.NewSession()
	checkpoint.Tasks = []*team.TodoItem{{ID: "legacy-task", Agent: "worker", Desc: "interrupted", Model: "warm-admission-model", Status: team.TaskInProgress}}
	if err := team.SaveSession(workspace, checkpoint); err != nil {
		t.Fatal(err)
	}
	session := &team.TeamSession{
		Dir:       t.TempDir(),
		Workspace: workspace,
		Config: agent.TeamConfig{
			Name:             "admission-before-probe",
			WorkerModel:      "ollama/warm-admission-model",
			CoordinatorModel: "ollama/warm-admission-model",
		},
		Agents: map[string]*agent.AgentDef{
			"worker": {Name: "worker", Role: "worker", Generation: agent.GenerationParams{Model: "ollama/warm-admission-model"}},
		},
	}

	_, err := loadTeamCommon(t.Context(), "admission-before-probe", session, server.URL+"/v1", "", nil, nil, nil, false, false, false)
	if err == nil || !strings.Contains(err.Error(), "legacy session has interrupted tasks") {
		t.Fatalf("loadTeamCommon error = %v, want execution-policy migration barrier", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("provider profile/capability requests before admission = %d, want 0", got)
	}
}

func TestConfiguredContextWindowIsAppliedWhenNoNet(t *testing.T) {
	modelID := "no-net-configured-context-model"
	team.RegisterConfiguredContextWindow([]string{modelID}, 16384)
	spec := team.GlobalModelSpecRegistry().GetSpec(modelID)
	if spec.ContextWindow != 16384 || spec.ContextWindowSource != "operator" || spec.IsEstimated {
		t.Fatalf("no-net configured context spec = %#v, want operator exact capacity", spec)
	}
}

func TestModelsInUseIncludesRolesExtraModelsAndModelList(t *testing.T) {
	session := &team.TeamSession{Config: agent.TeamConfig{Generation: agent.GenerationParams{Model: "main"}}}
	session.Agents = map[string]*agent.AgentDef{
		"worker": {Generation: agent.GenerationParams{Model: "worker"}, ExtraModels: []string{"extra"}},
	}
	models := modelsInUse(session, "sidecar", "guard", "judge", "reviewer", []config.ModelEntry{{ID: "catalog-model"}})
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		seen[model] = true
	}
	for _, model := range []string{"main", "worker", "extra", "sidecar", "guard", "judge", "reviewer", "catalog-model"} {
		if !seen[model] {
			t.Errorf("modelsInUse omitted %q: %v", model, models)
		}
	}
}

func TestApplyCLICompactionOverrides_InvalidPolicyUsesDefaults(t *testing.T) {
	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })
	opts.compactionMaxHistoryMessages = 0
	opts.compactionRetainHistoryMessages = 0
	opts.compactionVerifiedHistoryTargetTokens = 0
	opts.compactionToolOutputMaxBytes = 0
	opts.compactionToolOutputMaxRunes = 0
	opts.compactionToolOutputMaxTokens = 0
	opts.compactionDiagnosticMaxLines = 0
	opts.compactionDiagnosticMaxTokens = 0

	session := &team.TeamSession{}
	if err := applyCLICompactionOverrides(session); err != nil {
		t.Fatalf("applyCLICompactionOverrides failed: %v", err)
	}

	want := agent.DefaultCompactionPolicy()
	if session.Config.Compaction != want {
		t.Fatalf("compaction policy = %#v, want %#v", session.Config.Compaction, want)
	}
	if err := session.Config.Compaction.Validate(); err != nil {
		t.Fatalf("default compaction policy is invalid: %v", err)
	}
}

func TestChatExposesAndAppliesAllCompactionOverrides(t *testing.T) {
	for _, name := range []string{
		"compaction-max-history-messages",
		"compaction-retain-history-messages",
		"compaction-verified-history-target-tokens",
		"compaction-tool-output-max-bytes",
		"compaction-tool-output-max-runes",
		"compaction-tool-output-max-tokens",
		"compaction-diagnostic-max-lines",
		"compaction-diagnostic-max-tokens",
	} {
		if replCmd.Flags().Lookup(name) == nil {
			t.Fatalf("chat flag --%s is not registered", name)
		}
	}

	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })
	base := agent.DefaultCompactionPolicy()
	base.MaxHistoryMessages = 50
	base.RetainHistoryMessages = 40
	base.VerifiedHistoryTargetTokens = 9000
	base.ToolOutputMaxBytes = 2000
	base.ToolOutputMaxRunes = 500
	base.ToolOutputMaxTokens = 180
	base.DiagnosticMaxLines = 10
	base.DiagnosticMaxTokens = 90
	opts.compactionMaxHistoryMessages = 40
	opts.compactionRetainHistoryMessages = 30
	opts.compactionVerifiedHistoryTargetTokens = 8000
	opts.compactionToolOutputMaxBytes = 1000
	opts.compactionToolOutputMaxRunes = 200
	opts.compactionToolOutputMaxTokens = 100
	opts.compactionDiagnosticMaxLines = 8
	opts.compactionDiagnosticMaxTokens = 40
	session := &team.TeamSession{Config: agent.TeamConfig{Compaction: base}}
	if err := applyCLICompactionOverrides(session); err != nil {
		t.Fatal(err)
	}
	if got := session.Config.Compaction; got.MaxHistoryMessages != 40 || got.RetainHistoryMessages != 30 || got.VerifiedHistoryTargetTokens != 8000 || got.ToolOutputMaxBytes != 1000 || got.ToolOutputMaxRunes != 200 || got.ToolOutputMaxTokens != 100 || got.DiagnosticMaxLines != 8 || got.DiagnosticMaxTokens != 40 {
		t.Fatalf("chat compaction overrides = %#v", got)
	}
}

func TestCompactionCLIRejectsImpossibleToolOutputCapsAndKeepsZeroAsDefault(t *testing.T) {
	for _, name := range []string{"compaction-tool-output-max-bytes", "compaction-tool-output-max-runes", "compaction-tool-output-max-tokens"} {
		if replCmd.Flags().Lookup(name) == nil {
			t.Fatalf("compaction flag --%s is not registered for chat", name)
		}
	}

	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })
	for name, set := range map[string]func(){
		"bytes":  func() { opts.compactionToolOutputMaxBytes = 1 },
		"runes":  func() { opts.compactionToolOutputMaxRunes = 1 },
		"tokens": func() { opts.compactionToolOutputMaxTokens = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			opts = originalOpts
			set()
			if err := applyCLICompactionOverrides(&team.TeamSession{}); err == nil {
				t.Fatal("impossible CLI tool-output cap was accepted")
			}
		})
	}

	opts = originalOpts
	opts.compactionToolOutputMaxBytes = 0
	opts.compactionToolOutputMaxRunes = 0
	opts.compactionToolOutputMaxTokens = 0
	session := &team.TeamSession{}
	if err := applyCLICompactionOverrides(session); err != nil {
		t.Fatalf("zero CLI caps should retain defaults: %v", err)
	}
	if session.Config.Compaction != agent.DefaultCompactionPolicy() {
		t.Fatalf("zero CLI caps changed default policy: %#v", session.Config.Compaction)
	}
}

func TestLoadTeamCommon_RejectsStrictWorkspaceBeforeWrite(t *testing.T) {
	projDir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	if err := os.Chdir(projDir); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	// Target workspace is inside the subject project directory
	workspaceDir := filepath.Join(projDir, "workspace")

	session := &team.TeamSession{
		Workspace: workspaceDir,
		Dir:       filepath.Join(projDir, ".agent-teams", "test-team"),
		Config: agent.TeamConfig{
			Name:             "test-team",
			ExecutionProfile: "strict-verification",
		},
	}

	origProfile := opts.executionProfile
	opts.executionProfile = "strict-verification"
	t.Cleanup(func() {
		opts.executionProfile = origProfile
	})

	ctx := context.Background()
	_, err = loadTeamCommon(ctx, "test-team", session, "", "", nil, nil, nil, false, false, false)
	if err == nil {
		t.Fatal("expected workspace isolation error from loadTeamCommon, got nil")
	}

	// Verify that the rejected strict workspace directory WAS NOT CREATED on disk
	if _, statErr := os.Stat(workspaceDir); !os.IsNotExist(statErr) {
		t.Errorf("workspace directory %q was created despite isolation failure: %v", workspaceDir, statErr)
	}
}

func TestLoadTeamByName_RejectsStrictWorkspaceWithoutCreatingDirectory(t *testing.T) {
	projDir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	if err := os.Chdir(projDir); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	teamDir := filepath.Join(projDir, ".agent-teams", "dev-team")
	if err := os.MkdirAll(teamDir, 0o755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	teamYaml := `name: dev-team
description: Dev team
agents:
  helper:
    role: worker
`
	if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte(teamYaml), 0o644); err != nil {
		t.Fatalf("WriteFile team.yaml failed: %v", err)
	}

	origProfile := opts.executionProfile
	opts.executionProfile = "strict-verification"
	t.Cleanup(func() {
		opts.executionProfile = origProfile
	})

	parentWorkspace := filepath.Join(projDir, "workspace")
	expectedWorkspace := filepath.Join(parentWorkspace, "dev-team")

	registry := team.NewTeamRegistry([]string{filepath.Join(projDir, ".agent-teams")})
	ctx := context.Background()

	_, err = loadTeamByName(ctx, "dev-team", registry, "", "", nil, nil, nil, false, false)
	if err == nil {
		t.Fatal("expected workspace isolation error from loadTeamByName, got nil")
	}

	if _, statErr := os.Stat(parentWorkspace); !os.IsNotExist(statErr) {
		t.Errorf("expected parent workspace directory %q to not exist, but it was created: %v", parentWorkspace, statErr)
	}
	if _, statErr := os.Stat(expectedWorkspace); !os.IsNotExist(statErr) {
		t.Errorf("expected workspace directory %q to not exist, but it was created: %v", expectedWorkspace, statErr)
	}
}

func TestLoadTeamByName_DryRunDoesNotCreateWorkspace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })

	root := t.TempDir()
	teamDir := filepath.Join(root, "preview")
	if err := os.MkdirAll(teamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	teamYAML := "name: preview\nworker-model: ollama/fixture-model\ncoordinator-model: ollama/fixture-model\n"
	if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte(teamYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "analyst.md"), []byte("---\nname: analyst\nrole: worker\n---\nPreview tasks.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "must-not-exist")
	opts = runOptions{dryRun: true, canonicalRun: true, workspace: workspace, workspaceMode: "exact"}
	registry := team.NewTeamRegistry([]string{root})
	if err := registry.Discover(); err != nil {
		t.Fatal(err)
	}
	tc, err := loadTeamByName(t.Context(), "preview", registry, "", "", nil, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := tc.coordinator.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(workspace); !os.IsNotExist(err) {
		t.Fatalf("dry-run created workspace %q: %v", workspace, err)
	}
	wantSubject, err := workspacepkg.DiscoverSubjectRoot(currentWorkingDir())
	if err != nil {
		t.Fatal(err)
	}
	if tc.session.Scope.ControlRoot != workspace || tc.session.Scope.SubjectRoot != wantSubject {
		t.Fatalf("dry-run scope = %#v, want control %q subject %q", tc.session.Scope, workspace, wantSubject)
	}
	if tc.session.Scope.ContextScopeID != tc.session.Scope.SubjectRoot || tc.session.Workspace != tc.session.Scope.ControlRoot {
		t.Fatalf("dry-run compatibility aliases diverged: session=%#v", tc.session)
	}
}

func TestLoadTeamByName_ManagedDryRunDoesNotCreateState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })

	root := t.TempDir()
	project := filepath.Join(root, "project")
	teamSearch := filepath.Join(root, "teams")
	teamDir := filepath.Join(teamSearch, "preview")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(teamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte("name: preview\nworker-model: ollama/fixture-model\ncoordinator-model: ollama/fixture-model\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "analyst.md"), []byte("---\nname: analyst\nrole: worker\n---\nPreview tasks.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(root, "state")
	t.Setenv("HUFU_STATE_HOME", stateRoot)
	t.Chdir(project)
	opts = runOptions{dryRun: true, canonicalRun: true}
	registry := team.NewTeamRegistry([]string{teamSearch})
	if err := registry.Discover(); err != nil {
		t.Fatal(err)
	}
	tc, err := loadTeamByName(t.Context(), "preview", registry, "", "", nil, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.coordinator.Close() })
	result, err := tc.coordinator.DryRun(t.Context(), "preview")
	if err != nil {
		t.Fatal(err)
	}
	if !result.WorkspaceWouldCreate || result.SubjectRoot != project || tc.session.Scope.ProjectID != "" {
		t.Fatalf("managed preview result=%+v scope=%+v", result, tc.session.Scope)
	}
	if _, statErr := os.Stat(stateRoot); !os.IsNotExist(statErr) {
		t.Fatalf("managed dry-run created state root: %v", statErr)
	}
}

func TestLoadDefaultTeamManagedDryRunDoesNotRequirePersistedProjectID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })

	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(root, "state")
	t.Setenv("HUFU_STATE_HOME", stateRoot)
	t.Chdir(project)
	opts = runOptions{
		dryRun: true, canonicalRun: true,
		modelOverride: "ollama/fixture-model", coordinatorModelOverride: "ollama/fixture-model",
	}

	tc, err := loadDefaultTeam(t.Context(), "", "", nil, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.coordinator.Close() })
	result, err := tc.coordinator.DryRun(t.Context(), "preview")
	if err != nil {
		t.Fatal(err)
	}
	if !result.WorkspaceWouldCreate || result.SubjectRoot != project || tc.session.Scope.ProjectID != "" {
		t.Fatalf("managed default preview result=%+v scope=%+v", result, tc.session.Scope)
	}
	if _, statErr := os.Stat(stateRoot); !os.IsNotExist(statErr) {
		t.Fatalf("managed default dry-run created state root: %v", statErr)
	}
}

func TestLoadDefaultTeam_RejectsStrictWorkspaceWithoutCreatingDirectory(t *testing.T) {
	t.Setenv("HUFU_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	projDir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	if err := os.Chdir(projDir); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	origProfile := opts.executionProfile
	opts.executionProfile = "strict-verification"
	t.Cleanup(func() {
		opts.executionProfile = origProfile
	})

	parentWorkspace := filepath.Join(projDir, "workspace")
	expectedWorkspace := filepath.Join(parentWorkspace, "default")

	ctx := context.Background()
	_, err = loadDefaultTeam(ctx, "", "", nil, nil, nil, false, false)
	if err == nil {
		t.Fatal("expected workspace isolation error from loadDefaultTeam, got nil")
	}

	if _, statErr := os.Stat(parentWorkspace); !os.IsNotExist(statErr) {
		t.Errorf("expected parent workspace directory %q to not exist, but it was created: %v", parentWorkspace, statErr)
	}
	if _, statErr := os.Stat(expectedWorkspace); !os.IsNotExist(statErr) {
		t.Errorf("expected workspace directory %q to not exist, but it was created: %v", expectedWorkspace, statErr)
	}
}

func TestArchiveToMemory_SkipsWhenDisableHistoricalMemory(t *testing.T) {
	tmpDir := t.TempDir()
	session := &team.TeamSession{
		Workspace: tmpDir,
		Dir:       tmpDir,
		Config:    agent.TeamConfig{Name: "test-team", GoalMode: "exploratory"},
	}

	c, err := team.NewCoordinator(session, "", "", nil, nil, team.RoleModels{}, 2, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false)
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	freshProf, _ := team.GetBuiltinProfile(string(team.ProfileFreshVerification))
	c.SetExecutionProfile(freshProf)

	// Provide non-empty old session entries
	oldEntries := []team.SessionEntry{
		{Role: "user", Content: "hello"},
	}

	// archiveToMemory should return early without attempting store operations when DisableHistoricalMemory is true
	archiveToMemory(context.Background(), c, oldEntries)
}

func TestLoadTeamsForSegmentsSnapshotsAtMostOnceAndSeesWrites(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/show":
			_, _ = fmt.Fprint(w, `{"model_info":{"general.context_length":16384}}`)
		case "/api/ps":
			_, _ = fmt.Fprint(w, `{"models":[]}`)
		case "/v1/models":
			_, _ = fmt.Fprint(w, `{"data":[{"id":"fixture-model"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, tc := range []struct {
		name       string
		newSession bool
	}{
		{name: "resume"},
		{name: "new_session", newSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("TMPDIR", t.TempDir())
			originalOpts := opts
			t.Cleanup(func() { opts = originalOpts })

			teamSearch := t.TempDir()
			teamDir := filepath.Join(teamSearch, "fixture-team")
			if err := os.MkdirAll(teamDir, 0o755); err != nil {
				t.Fatal(err)
			}
			teamYAML := "name: fixture-team\nworker-model: ollama/fixture-model\ncoordinator-model: ollama/fixture-model\n"
			if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte(teamYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(teamDir, "worker.md"), []byte("---\nname: worker\nrole: worker\n---\nHandle work.\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			workspace := t.TempDir()
			canonicalWorkspace := canonicalRuntimePath(workspace)
			store, err := team.NewEventStore(workspace, "prior-run", "prior-session")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Append(team.RunEvent{
				Type:    string(team.EventRunStarted),
				RunID:   "prior-run",
				Actor:   "coordinator",
				Payload: []byte(`{"prompt":"prior"}`),
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if err := team.SaveSessionTree(workspace, team.NewSessionTree()); err != nil {
				t.Fatal(err)
			}
			priorSession := team.NewSession()
			priorSession.Entries = []team.SessionEntry{{Role: "user", Content: "prior request"}}
			priorSession.Tasks = []*team.TodoItem{{
				ID:              "prior-task",
				Agent:           "worker",
				Desc:            "completed prior work",
				Status:          team.TaskDone,
				ExecutionTarget: execution.ExecutionTarget{Backend: "ollama", Model: "fixture-model"},
			}}
			if err := team.SaveSession(workspace, priorSession); err != nil {
				t.Fatal(err)
			}

			registry := team.NewTeamRegistry([]string{teamSearch})
			if err := registry.Discover(); err != nil {
				t.Fatal(err)
			}

			opts = runOptions{
				providerURL:   server.URL + "/v1",
				workspace:     workspace,
				workspaceMode: "exact",
				newSession:    tc.newSession,
				canonicalRun:  true,
			}

			baseSnapshots := runtimestore.SnapshotCount(canonicalWorkspace)
			warnings := newExecutionCompatibilityWarningState(workspace)
			loadedTeams, _, err := loadTeamsForSegments(
				t.Context(),
				[]team.PromptSegment{{Type: team.SegmentSwitchTeam, Name: "fixture-team", Content: "next task"}},
				registry,
				nil,
				nil,
				nil,
				warnings,
			)
			if err != nil {
				t.Fatalf("loadTeamsForSegments failed: %v", err)
			}
			tcLoaded := loadedTeams["fixture-team"]
			if tcLoaded == nil || tcLoaded.coordinator == nil {
				t.Fatalf("missing loaded team context: %#v", loadedTeams)
			}
			if tcLoaded.session.Workspace != canonicalWorkspace {
				t.Fatalf("session.Workspace = %q, want canonical %q", tcLoaded.session.Workspace, canonicalWorkspace)
			}
			if closeErr := closeTeamContexts(loadedTeams); closeErr != nil {
				t.Fatalf("closeTeamContexts failed: %v", closeErr)
			}

			if got := runtimestore.SnapshotCount(canonicalWorkspace) - baseSnapshots; got > 1 {
				t.Fatalf("loadTeamsForSegments took %d snapshots, want <= 1", got)
			}

			reloaded := team.LoadSession(workspace)
			if reloaded == nil {
				t.Fatal("reloaded session is nil")
			}
			if tc.newSession && (len(reloaded.Tasks) != 0 || len(reloaded.Entries) != 0) {
				t.Fatalf("newSession retained prior checkpoint state: tasks=%d entries=%d", len(reloaded.Tasks), len(reloaded.Entries))
			}
			if !tc.newSession && (len(reloaded.Tasks) != 1 || reloaded.Tasks[0].ID != "prior-task" || len(reloaded.Entries) != 1) {
				t.Fatalf("resume lost prior checkpoint state: tasks=%+v entries=%+v", reloaded.Tasks, reloaded.Entries)
			}

			entries, err := os.ReadDir(os.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("team load leaked snapshot temp entries: %v", entries)
			}
		})
	}

	t.Run("derived_branch", func(t *testing.T) {
		f := derivedCLIFixture(t)
		t.Setenv("TMPDIR", t.TempDir())
		if _, err := runCLI(t, "session", "fork", "main", "--new-task", "--name", "investigation", "--workspace", f.control, "--json"); err != nil {
			t.Fatal(err)
		}
		teamSearch := filepath.Join(f.subject, ".agent-teams")
		teamDir := filepath.Join(teamSearch, "dev")
		if err := os.MkdirAll(teamDir, 0o755); err != nil {
			t.Fatal(err)
		}
		teamYAML := "name: dev\nworker-model: ollama/fixture-model\ncoordinator-model: ollama/fixture-model\nworkflow:\n  phases: [prepare, verify]\npolicies:\n  allow_phase_skip: true\ndelegation:\n  bind-task-goal-contracts: true\ntasks:\n  - id: prepare\n    agent: worker\n    phase: prepare\n    side_effect: none\n    execution:\n      requires_result: true\n  - id: verify\n    agent: worker\n    phase: verify\n    side_effect: none\n    execution:\n      requires_result: true\n"
		if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte(teamYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(teamDir, "worker.md"), []byte("---\nname: worker\nrole: worker\n---\nHandle work.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(f.subject)
		registry := team.NewTeamRegistry([]string{teamSearch})
		if err := registry.Discover(); err != nil {
			t.Fatal(err)
		}

		segments := []team.PromptSegment{{Type: team.SegmentSwitchTeam, Name: "dev", Content: "fresh derived task"}}
		opts = runOptions{
			providerURL:   server.URL + "/v1",
			agentTeamName: "dev",
			intent:        "execute",
			canonicalRun:  true,
		}
		loadCtx := derivedRunContext(t.Context(), segments, registry)
		canonicalWorkspace := canonicalRuntimePath(f.control)
		baseSnapshots := runtimestore.SnapshotCount(canonicalWorkspace)
		warnings := newExecutionCompatibilityWarningState("")
		loadedTeams, _, err := loadTeamsForSegments(loadCtx, segments, registry, nil, nil, nil, warnings)
		if err != nil {
			t.Fatalf("derived branch loadTeamsForSegments failed: %v", err)
		}
		tcLoaded := loadedTeams["dev"]
		if tcLoaded == nil || tcLoaded.coordinator == nil {
			t.Fatalf("missing derived team context: %#v", loadedTeams)
		}
		if tcLoaded.session.Workspace != canonicalWorkspace {
			t.Fatalf("session.Workspace = %q, want canonical %q", tcLoaded.session.Workspace, canonicalWorkspace)
		}
		if closeErr := closeTeamContexts(loadedTeams); closeErr != nil {
			t.Fatalf("closeTeamContexts failed: %v", closeErr)
		}
		if got := runtimestore.SnapshotCount(canonicalWorkspace) - baseSnapshots; got > 1 {
			t.Fatalf("derived branch loadTeamsForSegments took %d snapshots, want <= 1", got)
		}
		entries, err := os.ReadDir(os.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("derived branch load leaked snapshot temp entries: %v", entries)
		}
	})
}
