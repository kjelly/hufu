package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
)

// resolverPreviewTeamYAML declares a typed input whose value comes from a
// deterministic resolver, the shape hufu-code-review uses for review.scope.
// The resolver reports "3" at bytes 12-13 of "review last 3 commits".
const resolverPreviewTeamYAML = `apiVersion: hufu.io/v1alpha1
kind: AgentTeam
metadata:
  name: resolver-preview
spec:
  worker-model: ollama/fixture-worker
  coordinator-model: ollama/fixture-coordinator
  sidecar-model: ollama/fixture-sidecar
  judge-model: ollama/fixture-judge
  inputs:
    count:
      type: integer
      required: true
      resolver:
        id: count-v1
        capability: resolve-count
        type: resolve_count
        source: invocation_prompt
        side_effect: none
        timeout: 5
  action-providers:
    resolve-count:
      command: [/bin/sh, -c, 'cat >/dev/null; printf "{\"status\":\"matched\",\"value\":3,\"evidence\":[{\"source\":\"prompt\",\"start\":12,\"end\":13,\"kind\":\"count\"}],\"resolver_version\":\"1\"}"']
`

// loadDryRunFixtureTeam loads a one-worker team through the CLI dry-run
// path. HOME is isolated from the developer's ~/.config/hufu/hufu.yaml;
// homeYAML and projectYAML, when set, become the two hufu.yaml layers.
func loadDryRunFixtureTeam(t *testing.T, name, teamYAML, homeYAML, projectYAML string) (tc *teamContext, stateRoot string) {
	t.Helper()
	root := setupDryRunProject(t, homeYAML, projectYAML)
	teamSearch := filepath.Join(root, "teams")
	teamDir := filepath.Join(teamSearch, name)
	if err := os.MkdirAll(teamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(teamDir, "team.yaml"):  teamYAML,
		filepath.Join(teamDir, "analyst.md"): "---\nname: analyst\nrole: worker\n---\nPreview tasks.\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	registry := team.NewTeamRegistry([]string{teamSearch})
	if err := registry.Discover(); err != nil {
		t.Fatal(err)
	}
	tc, err := loadTeamByName(t.Context(), name, registry, "", "", nil, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	return tc, filepath.Join(root, "state")
}

func setupDryRunProject(t *testing.T, homeYAML, projectYAML string) string {
	t.Helper()
	originalOpts := opts
	t.Cleanup(func() { opts = originalOpts })

	root := t.TempDir()
	project := filepath.Join(root, "project")
	home := filepath.Join(root, "home")
	homeConfig := filepath.Join(home, ".config", "hufu")
	for _, dir := range []string{filepath.Join(project, ".git"), homeConfig} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(homeConfig, "hufu.yaml"): homeYAML,
		filepath.Join(project, "hufu.yaml"):    projectYAML,
	}
	for path, content := range files {
		if content == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HUFU_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("HOME", home)
	t.Chdir(project)
	opts = runOptions{dryRun: true, canonicalRun: true}
	return root
}

func TestLoadTeamDryRunResolvesRunInputsWithFrozenPolicy(t *testing.T) {
	tc, stateRoot := loadDryRunFixtureTeam(t, "resolver-preview", resolverPreviewTeamYAML, "", "")
	result, err := tc.coordinator.DryRun(t.Context(), "review last 3 commits")
	if err != nil {
		t.Fatalf("DryRun() error = %v", err)
	}

	inputs := result.ResolvedRunInputs
	if inputs == nil || len(inputs.Inputs) != 1 {
		t.Fatalf("resolved run inputs = %#v, want one resolved input", inputs)
	}
	if got := inputs.Inputs[0]; got.Name != "count" || string(got.CanonicalValue) != "3" || got.Source != team.RunInputSourceResolver {
		t.Fatalf("resolved input = %+v, want count=3 from resolver", got)
	}

	tests := []struct {
		role string
		got  string
		want string
	}{
		{role: "worker", got: result.WorkerTarget, want: "ollama/fixture-worker"},
		{role: "coordinator", got: result.CoordinatorTarget, want: "ollama/fixture-coordinator"},
		{role: "sidecar", got: result.SidecarTarget, want: "ollama/fixture-sidecar"},
		{role: "guard falls back to sidecar", got: result.GuardTarget, want: "ollama/fixture-sidecar"},
		{role: "judge", got: result.JudgeTarget, want: "ollama/fixture-judge"},
		{role: "plan reviewer falls back to coordinator", got: result.PlanReviewerTarget, want: "ollama/fixture-coordinator"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s target = %q, want %q", tt.role, tt.got, tt.want)
		}
	}
	if _, statErr := os.Stat(stateRoot); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run created state root: %v", statErr)
	}
}

func TestLoadTeamDryRunShowsTeamRouteAsWorkerDefault(t *testing.T) {
	const teamYAML = "name: route-preview\ncoordinator-model: ollama/fixture-coordinator\nexecution-route: review\n"
	// The home model names a backend nothing defines. The team route makes it
	// an unused default, so it must neither fail preflight nor show up.
	tc, _ := loadDryRunFixtureTeam(t, "route-preview", teamYAML,
		"model: bogus/unused\nsidecar-model: ollama/home-sidecar\n",
		"execution-routes:\n  review:\n    candidates: [ollama/a, ollama/b]\n    fallback-on: [rate_limited]\n")
	result, err := tc.coordinator.DryRun(t.Context(), "preview")
	if err != nil {
		t.Fatalf("DryRun() error = %v", err)
	}
	if result.WorkerTarget != "" || result.WorkerRoute != "review" || !slices.Equal(result.WorkerRouteCandidates, []string{"ollama/a", "ollama/b"}) {
		t.Fatalf("worker target = %q route = %q candidates = %v, want route review with no worker target", result.WorkerTarget, result.WorkerRoute, result.WorkerRouteCandidates)
	}
	for _, info := range result.Agents {
		if info.Role == "worker" && info.ExecutionTarget != "ollama/a" {
			t.Errorf("worker %s target = %q, want the route's first candidate", info.Name, info.ExecutionTarget)
		}
	}
	output := formatDryRun(result, tc.roleSources)
	for _, want := range []string{
		"route review → ollama/a, ollama/b",
		"execution-route; candidates from ./hufu.yaml)",
		"ollama/home-sidecar",
		"(~/.config/hufu/hufu.yaml sidecar-model)",
		"(coordinator fallback)",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("dry-run output missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "bogus/unused") {
		t.Errorf("dry-run output shows the unused hufu.yaml model:\n%s", output)
	}
}

func TestFormatDryRunListsEachRoleTargetOnce(t *testing.T) {
	output := formatDryRun(&team.DryRunResult{
		TeamName:           "preview",
		WorkerTarget:       "ollama/worker",
		CoordinatorTarget:  "ollama/coordinator",
		SidecarTarget:      "ollama/sidecar",
		GuardTarget:        "ollama/guard",
		JudgeTarget:        "ollama/judge",
		PlanReviewerTarget: "ollama/plan-reviewer",
	}, nil)
	tests := []struct {
		label  string
		target string
	}{
		{label: "Worker:", target: "ollama/worker"},
		{label: "Coordinator:", target: "ollama/coordinator"},
		{label: "Sidecar:", target: "ollama/sidecar"},
		{label: "Guard:", target: "ollama/guard"},
		{label: "Judge:", target: "ollama/judge"},
		{label: "Plan reviewer:", target: "ollama/plan-reviewer"},
	}
	for _, tt := range tests {
		lines := 0
		for line := range strings.SplitSeq(output, "\n") {
			if strings.Contains(line, tt.label) && strings.HasSuffix(strings.TrimSpace(line), tt.target) {
				lines++
			}
		}
		if lines != 1 {
			t.Errorf("%s %s appears on %d lines, want 1:\n%s", tt.label, tt.target, lines, output)
		}
	}
}

func TestLoadTeamDryRunShowsDecisionRuntimeAndPerPointOverrides(t *testing.T) {
	const teamYAML = `name: decision-preview
worker-model: ollama/fixture-worker
coordinator-model: ollama/fixture-coordinator
sidecar-model: ollama/team-sidecar
control-decisions:
  mode: active
  points:
    agent-matcher:
      backend: sidecar
      timeout: 6s
    guard-reviewer:
      min-confidence: 0.99
`
	const homeYAML = `decision-runtime:
  systemone:
    model: home-clef
    endpoint: http://127.0.0.1:11434/v1/systemone
    timeout: 20s
`
	tc, _ := loadDryRunFixtureTeam(t, "decision-preview", teamYAML, homeYAML, "")
	result, err := tc.coordinator.DryRun(t.Context(), "preview")
	if err != nil {
		t.Fatalf("DryRun() error = %v", err)
	}
	if result.DecisionRuntime == nil || result.DecisionRuntime.Shared.Backend != "systemone" || result.DecisionRuntime.Shared.Model != "home-clef" {
		t.Fatalf("DecisionRuntime = %#v", result.DecisionRuntime)
	}
	text := formatDryRun(result, tc.roleSources)
	for _, want := range []string{
		"─── Decision Runtime ───",
		"Shared: backend=systemone model=home-clef",
		"agent-matcher: mode=active backend=sidecar model=ollama/team-sidecar timeout=6s",
		"guard-reviewer: mode=active min-confidence=0.99 backend=systemone model=home-clef",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dry-run text missing %q:\n%s", want, text)
		}
	}
	var jsonBuf bytes.Buffer
	if err := writeDryRunJSON(&jsonBuf, result, tc.roleSources); err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["decision_runtime"] == nil {
		t.Fatalf("dry-run JSON missing decision_runtime: %s", jsonBuf.String())
	}
}

func TestLoadTeamDryRunResolvesBundledOperatorStepRisk(t *testing.T) {
	teamSearch, err := filepath.Abs("../../.agent-teams")
	if err != nil {
		t.Fatal(err)
	}
	const endpoint = "http://127.0.0.1:12345/v1/systemone"
	const keyEnv = "HUFU_TEST_STEP_RISK_KEY"
	const models = "worker-model: ollama/fixture-worker\ncoordinator-model: ollama/fixture-coordinator\nsidecar-model: ollama/fixture-sidecar\n"
	const sharedTransport = "decision-runtime:\n  systemone:\n    model: fixture-risk\n    endpoint: " + endpoint + "\n    api-key-env: " + keyEnv + "\n"
	for _, tt := range []struct {
		name               string
		decisionYAML       string
		timeout            time.Duration
		timeoutFromDefault bool
	}{
		{name: "missing model"},
		{name: "default timeout", decisionYAML: sharedTransport, timeout: 5 * time.Second, timeoutFromDefault: true},
		{name: "configured timeout", decisionYAML: sharedTransport + "    timeout: 20s\n", timeout: 20 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := setupDryRunProject(t, models+tt.decisionYAML, "")
			t.Setenv(keyEnv, "fixture-only")
			registry := team.NewTeamRegistry([]string{teamSearch})
			if err := registry.Discover(); err != nil {
				t.Fatal(err)
			}
			tc, err := loadTeamByName(t.Context(), "operator", registry, "", "", nil, nil, nil, false, false)
			if tc != nil {
				t.Cleanup(func() { _ = tc.Close() })
			}
			if tt.decisionYAML == "" {
				if err == nil || !strings.Contains(err.Error(), "decision-primitives.step-risk") || !strings.Contains(err.Error(), "systemone model is required") {
					t.Fatalf("loadTeamByName() error = %v, want missing System One model for step-risk", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			result, err := tc.coordinator.DryRun(t.Context(), "preview")
			if err != nil {
				t.Fatal(err)
			}
			if result.DecisionRuntime == nil {
				t.Fatal("dry-run missing decision runtime")
			}
			primitives := result.DecisionRuntime.Primitives
			index := slices.IndexFunc(primitives, func(p team.DryRunDecisionPrimitive) bool { return p.Name == "step-risk" })
			if index < 0 {
				t.Fatalf("dry-run missing step-risk in %+v", primitives)
			}
			got := primitives[index].Transport
			if got.Backend != "systemone" || got.Model != "fixture-risk" || got.Endpoint != endpoint || got.APIKeyEnv != keyEnv || got.Timeout != tt.timeout {
				t.Errorf("step-risk transport = %+v, want inherited System One transport with %v timeout", got, tt.timeout)
			}
			homeSource := filepath.Join(root, "home", ".config", "hufu", "hufu.yaml")
			wantTimeoutSource := homeSource
			if tt.timeoutFromDefault {
				wantTimeoutSource = "default"
			}
			wantSources := map[string]string{
				"backend": "entry", "model": homeSource, "endpoint": homeSource,
				"authentication": homeSource, "timeout": wantTimeoutSource,
			}
			if !maps.Equal(got.Sources, wantSources) {
				t.Errorf("step-risk sources = %v, want %v", got.Sources, wantSources)
			}
		})
	}
}

func TestSymlinkedTeamListAndDryRun(t *testing.T) {
	const models = "worker-model: ollama/fixture-worker\ncoordinator-model: ollama/fixture-coordinator\nsidecar-model: ollama/fixture-sidecar\njudge-model: ollama/fixture-judge\n"
	root := setupDryRunProject(t, models, "")

	externalDir := filepath.Join(root, "external-repo", "upstream-team")
	if err := os.MkdirAll(externalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const teamYAML = `apiVersion: hufu.io/v1alpha1
kind: AgentTeam
metadata:
  name: upstream-team
spec:
  description: Symlinked team fixture
`
	files := map[string]string{
		filepath.Join(externalDir, "team.yaml"):  teamYAML,
		filepath.Join(externalDir, "analyst.md"): "---\nname: analyst\nrole: worker\n---\nPreview tasks.\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	projectSearch := filepath.Join(root, "project", ".agent-teams")
	if err := os.MkdirAll(projectSearch, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(projectSearch, "linked-alias")
	if err := os.Symlink(externalDir, linkPath); err != nil {
		t.Fatal(err)
	}

	registry := team.NewTeamRegistry([]string{projectSearch})
	if err := registry.Discover(); err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	resolved, err := registry.Resolve("linked-alias")
	if err != nil {
		t.Fatalf("Resolve(linked-alias) error = %v", err)
	}
	if resolved != linkPath {
		t.Fatalf("Resolve(linked-alias) = %q, want %q", resolved, linkPath)
	}

	record, _, err := collectListedTeamChecked("linked-alias", resolved)
	if err != nil {
		t.Fatalf("collectListedTeamChecked() error = %v", err)
	}
	if record.Name != "linked-alias" || len(record.Agents) == 0 {
		t.Fatalf("listed record = %+v, want team linked-alias with agents", record)
	}

	tc, err := loadTeamByName(t.Context(), "linked-alias", registry, "", "", nil, nil, nil, false, false)
	if err != nil {
		t.Fatalf("loadTeamByName() error = %v", err)
	}
	t.Cleanup(func() { _ = tc.Close() })

	result, err := tc.coordinator.DryRun(t.Context(), "preview symlinked team")
	if err != nil {
		t.Fatalf("DryRun() error = %v", err)
	}
	if len(result.Agents) == 0 {
		t.Fatalf("DryRun() returned no agents: %+v", result)
	}
}

func TestUnselectedSymlinkedTeamExcludedFromAllowedPathsAndDraftMigration(t *testing.T) {
	root := setupDryRunProject(t, "", "")

	projectSearch := filepath.Join(root, "project", ".agent-teams")
	selectedDir := filepath.Join(projectSearch, "selected-team")
	selectedDraftDir := filepath.Join(selectedDir, "skills", "draft-selected")
	if err := os.MkdirAll(selectedDraftDir, 0o755); err != nil {
		t.Fatal(err)
	}

	externalDir := filepath.Join(root, "external-repo", "other-team")
	externalDraftDir := filepath.Join(externalDir, "skills", "draft-external")
	if err := os.MkdirAll(externalDraftDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const selectedTeamYAML = `apiVersion: hufu.io/v1alpha1
kind: AgentTeam
metadata:
  name: selected-team
spec:
  description: Selected local team
`
	const externalTeamYAML = `apiVersion: hufu.io/v1alpha1
kind: AgentTeam
metadata:
  name: other-team
spec:
  description: External symlinked team
`
	files := map[string]string{
		filepath.Join(selectedDir, "team.yaml"):  selectedTeamYAML,
		filepath.Join(selectedDir, "analyst.md"): "---\nname: analyst\nrole: worker\n---\nWork.\n",
		filepath.Join(selectedDraftDir, "SKILL.md"): "---\nname: draft-selected\ndescription: selected draft\n---\nBody.\n",
		filepath.Join(externalDir, "team.yaml"):  externalTeamYAML,
		filepath.Join(externalDir, "worker.md"):  "---\nname: worker\nrole: worker\n---\nExternal work.\n",
		filepath.Join(externalDir, "secret.txt"): "outside-consent\n",
		filepath.Join(externalDraftDir, "SKILL.md"): "---\nname: draft-external\ndescription: external draft\n---\nBody.\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	linkPath := filepath.Join(projectSearch, "unselected-alias")
	if err := os.Symlink(externalDir, linkPath); err != nil {
		t.Fatal(err)
	}
	homeSearch := filepath.Join(root, "home", ".agent-teams")
	if err := os.MkdirAll(homeSearch, 0o755); err != nil {
		t.Fatal(err)
	}
	homeLink := filepath.Join(homeSearch, "home-unselected-alias")
	if err := os.Symlink(externalDir, homeLink); err != nil {
		t.Fatal(err)
	}

	registry := team.NewTeamRegistry([]string{projectSearch, homeSearch})
	if err := registry.Discover(); err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	for teamName, wantLink := range map[string]string{
		"unselected-alias":      linkPath,
		"home-unselected-alias": homeLink,
	} {
		resolved, err := registry.Resolve(teamName)
		if err != nil {
			t.Fatalf("Resolve(%q) error = %v", teamName, err)
		}
		if resolved != wantLink {
			t.Fatalf("Resolve(%q) = %q, want %q", teamName, resolved, wantLink)
		}
	}

	selectedSession, err := team.LoadTeam(selectedDir, nil, nil, team.DefaultProviderRegistry)
	if err != nil {
		t.Fatalf("LoadTeam(selectedDir) error = %v", err)
	}
	allowedPaths := buildAllowedPaths(selectedSession, registry, &config.Config{})

	for _, denied := range []string{
		externalDir,
		filepath.Join(externalDir, "secret.txt"),
		filepath.Join(externalDir, "skills", "draft-external", "SKILL.md"),
		linkPath,
		filepath.Join(linkPath, "secret.txt"),
		filepath.Join(linkPath, "nonexistent.txt"),
		filepath.Join(linkPath, "missing-subdir", "new.txt"),
		homeLink,
		filepath.Join(homeLink, "secret.txt"),
		filepath.Join(homeLink, "missing-subdir", "new.txt"),
	} {
		if tools.IsPathAllowed(denied, allowedPaths) {
			t.Errorf("IsPathAllowed(%q) = true for unselected external symlinked team, want false", denied)
		}
	}
	if !tools.IsPathAllowed(filepath.Join(selectedDir, "team.yaml"), allowedPaths) {
		t.Errorf("IsPathAllowed(selected team.yaml) = false, want true")
	}

	migrateLegacyDrafts(teamSkillDirs(selectedSession))
	if _, err := os.Stat(externalDraftDir); err != nil {
		t.Errorf("unselected external draft %q was unexpectedly moved or removed: %v", externalDraftDir, err)
	}
	migratedExternal := filepath.Join(externalDir, "skills", "drafts", "draft-external")
	if _, err := os.Stat(migratedExternal); !os.IsNotExist(err) {
		t.Errorf("unselected external draft migrated to %q (err=%v), want untouched", migratedExternal, err)
	}
	migratedSelected := filepath.Join(selectedDir, "skills", "drafts", "draft-selected")
	if _, err := os.Stat(migratedSelected); err != nil {
		t.Errorf("selected team draft was not migrated to %q: %v", migratedSelected, err)
	}

	selectedExternalSession, err := team.LoadTeam(linkPath, nil, nil, team.DefaultProviderRegistry)
	if err != nil {
		t.Fatalf("LoadTeam(linkPath) error = %v", err)
	}
	externalAllowed := buildAllowedPaths(selectedExternalSession, registry, &config.Config{})
	for _, allowed := range []string{
		filepath.Join(externalDir, "team.yaml"),
		filepath.Join(linkPath, "team.yaml"),
	} {
		if !tools.IsPathAllowed(allowed, externalAllowed) {
			t.Errorf("IsPathAllowed(%q) = false when symlinked team is selected, want true", allowed)
		}
	}
}
