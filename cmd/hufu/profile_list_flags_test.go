package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/kjelly/hufu/internal/team"
)

func TestRunProfileListInputAndVarFilesPreserveOrderAndExpandPerItem(t *testing.T) {
	const secretDirName = "secret-cfg-dir-no-leak"
	root := setupDryRunProject(t, `profiles:
  user-list:
    team: review-preview
    input-file:
      - ./relative,inputs.yaml
      - "${CFG_DIR}/extra inputs,v2.yaml"
    var-file:
      - ~/base.env
      - "${CFG_DIR}/override vars.yaml"
`, "")
	cfgDir := filepath.Join(root, secretDirName)
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CFG_DIR", cfgDir)

	relInputs := filepath.Join(root, "project", "relative,inputs.yaml")
	extraInputs := filepath.Join(cfgDir, "extra inputs,v2.yaml")
	baseVars := filepath.Join(root, "home", "base.env")
	overrideVars := filepath.Join(cfgDir, "override vars.yaml")

	if err := os.WriteFile(relInputs, []byte("pr.repo: kjelly/hufu\npr.count: 9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraInputs, []byte("pr.count: 9\npr.note: \"literal ${HOME} and ~,comma\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baseVars, []byte("project_note=from-base-${HOME}\nkeep_first=preserved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overrideVars, []byte("project_note: \"from-override-~\"\nextra_second: \"second\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, err := resolveProfileCommand(t, "user-list")
	if err != nil {
		t.Fatalf("resolveProfileCommand: %v", err)
	}
	wantInputs := []string{"./relative,inputs.yaml", extraInputs}
	if !slices.Equal(resolved.inputFiles, wantInputs) {
		t.Fatalf("inputFiles = %q, want %q", resolved.inputFiles, wantInputs)
	}
	wantVars := []string{baseVars, overrideVars}
	if !slices.Equal(resolved.varFiles, wantVars) {
		t.Fatalf("varFiles = %q, want %q", resolved.varFiles, wantVars)
	}

	vars, err := team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
	if err != nil {
		t.Fatalf("ResolveVars: %v", err)
	}
	if vars["keep_first"] != "preserved" || vars["project_note"] != "from-override-~" || vars["extra_second"] != "second" {
		t.Fatalf("vars = %v, want second var-file to override project_note while preserving keep_first", vars)
	}

	registry := writeProfileFixtureTeam(t, root, "review-preview", profileInputPreviewTeamYAML)
	opts = resolved
	tcLoaded, err := loadTeamByName(t.Context(), "review-preview", registry, "", "", nil, vars, nil, false, false)
	if err != nil {
		t.Fatalf("loadTeamByName: %v", err)
	}
	t.Cleanup(func() { _ = tcLoaded.Close() })
	if err := configureRunInputAssignments(map[string]*teamContext{"review-preview": tcLoaded}); err != nil {
		t.Fatalf("configureRunInputAssignments: %v", err)
	}
	dryResult, err := tcLoaded.coordinator.DryRun(t.Context(), "check")
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if dryResult.ResolvedRunInputs == nil || len(dryResult.ResolvedRunInputs.Inputs) != 3 {
		t.Fatalf("resolved inputs = %#v, want 3 entries", dryResult.ResolvedRunInputs)
	}
	got := map[string]team.ResolvedRunInput{}
	for _, item := range dryResult.ResolvedRunInputs.Inputs {
		got[item.Name] = item
	}
	if string(got["pr.repo"].CanonicalValue) != `"kjelly/hufu"` ||
		string(got["pr.count"].CanonicalValue) != "9" ||
		string(got["pr.note"].CanonicalValue) != `"literal ${HOME} and ~,comma"` {
		t.Fatalf("resolved inputs = %+v", got)
	}
	// Provenance for the second file must keep the configured env-var template, not the expanded secret directory,
	// and shared identical keys record evidence in file list order.
	if len(got["pr.count"].Evidence) != 2 ||
		got["pr.count"].Evidence[0].Location != "./relative,inputs.yaml:pr.count" ||
		got["pr.count"].Evidence[1].Location != "${CFG_DIR}/extra inputs,v2.yaml:pr.count" {
		t.Fatalf("pr.count evidence = %+v", got["pr.count"].Evidence)
	}
	if len(got["pr.note"].Evidence) != 1 ||
		got["pr.note"].Evidence[0].Location != "${CFG_DIR}/extra inputs,v2.yaml:pr.note" ||
		strings.Contains(got["pr.note"].Evidence[0].Location, secretDirName) {
		t.Fatalf("pr.note evidence = %+v, leaked secret or lost configured name", got["pr.note"].Evidence)
	}
	if tcLoaded.session.Config.Vars["project_note"] != "from-override-~" {
		t.Fatalf("session project_note = %q", tcLoaded.session.Config.Vars["project_note"])
	}
}

func TestRunProfileListRejectsInvalidEntriesAtomically(t *testing.T) {
	const secretVal = "secret-env-val-must-not-leak"
	t.Setenv("LIST_SECRET_DIR", filepath.Join(t.TempDir(), secretVal))

	tests := []struct {
		name    string
		profile string
		wantSub []string
		notSub  []string
	}{
		{
			name:    "input-file trailing null",
			profile: "input-file: [base.yaml, null]",
			wantSub: []string{`profile "bad"`, `--input-file[2]`, `hufu.yaml`, `path is empty`},
		},
		{
			name:    "var-file block list blank dash",
			profile: "var-file:\n      - base.env\n      -\n      - third.env",
			wantSub: []string{`profile "bad"`, `--var-file[2]`, `hufu.yaml`, `path is empty`},
		},
		{
			name:    "input-file quoted empty item",
			profile: "input-file: [base.yaml, \"\"]",
			wantSub: []string{`profile "bad"`, `--input-file[2]`, `hufu.yaml`, `path is empty`},
		},
		{
			name:    "var-file whitespace-only item",
			profile: "var-file: [base.env, \"   \"]",
			wantSub: []string{`profile "bad"`, `--var-file[2]`, `hufu.yaml`, `path is empty`},
		},
		{
			name:    "input-file empty list",
			profile: "input-file: []",
			wantSub: []string{`profile "bad"`, `--input-file`, `hufu.yaml`, `list must not be empty`},
		},
		{
			name:    "var-file empty list",
			profile: "var-file: []",
			wantSub: []string{`profile "bad"`, `--var-file`, `hufu.yaml`, `list must not be empty`},
		},
		{
			name:    "input-file unset env var in second item",
			profile: "input-file: [\"${LIST_SECRET_DIR}/ok.yaml\", \"${MISSING_LIST_ENV}/override.yaml\"]",
			wantSub: []string{`profile "bad"`, `--input-file[2]`, `hufu.yaml`, `MISSING_LIST_ENV`},
			notSub:  []string{secretVal},
		},
		{
			name:    "single-value flag rejects list",
			profile: "model: [a, b]",
			wantSub: []string{`profile "bad"`, `--model`, `hufu.yaml`, `list values are not supported`},
		},
		{
			name:    "bool flag rejects list",
			profile: "dry-run: [true]",
			wantSub: []string{`profile "bad"`, `--dry-run`, `hufu.yaml`, `list values are not supported`},
		},
		{
			name:    "worker-model rejects list",
			profile: "worker-model: [coder=a, reviewer=b]",
			wantSub: []string{`profile "bad"`, `--worker-model`, `hufu.yaml`, `list values are not supported`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupDryRunProject(t, "", "profiles:\n  bad:\n    "+tt.profile+"\n")
			resolved, err := resolveProfileCommand(t, "bad")
			if err == nil {
				t.Fatalf("expected error, got nil (resolved=%+v)", resolved)
			}
			for _, sub := range tt.wantSub {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing %q", err.Error(), sub)
				}
			}
			for _, bad := range tt.notSub {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("error %q leaked %q", err.Error(), bad)
				}
			}
			// Atomic validation: failed list must not leave partial inputs or provenance.
			if len(opts.inputFiles) != 0 || len(opts.varFiles) != 0 {
				t.Fatalf("partial profile paths applied on error: input=%q var=%q", opts.inputFiles, opts.varFiles)
			}
			if len(opts.profilePathNames) != 0 {
				t.Fatalf("profilePathNames populated on error: %v", opts.profilePathNames)
			}
		})
	}
}

func TestRunProfileListMissingFileErrorReportsConfiguredName(t *testing.T) {
	const secret = "secret-list-token-no-leak"
	dir := filepath.Join(t.TempDir(), secret)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LIST_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "base.yaml"), []byte("pr.repo: kjelly/hufu\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base.env"), []byte("project_note=ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	setupDryRunProject(t, "", `profiles:
  p:
    input-file:
      - ${LIST_DIR}/base.yaml
      - ${LIST_DIR}/missing-input.yaml
    var-file:
      - ${LIST_DIR}/base.env
      - ${LIST_DIR}/missing.env
`)
	resolved, err := resolveProfileCommand(t, "p")
	if err != nil {
		t.Fatalf("resolveProfileCommand: %v", err)
	}

	_, inErr := readRunInputAssignments(nil, resolved.inputFiles, resolved.profilePathNames["input-file"])
	if inErr == nil {
		t.Fatal("expected error for missing input-file")
	}
	if !strings.Contains(inErr.Error(), "${LIST_DIR}/missing-input.yaml") || strings.Contains(inErr.Error(), secret) {
		t.Fatalf("input-file error = %q", inErr.Error())
	}
	var pathErr *fs.PathError
	if !errors.As(inErr, &pathErr) || pathErr.Path != "${LIST_DIR}/missing-input.yaml" {
		t.Fatalf("PathError = %+v", pathErr)
	}

	_, varErr := team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
	if varErr == nil {
		t.Fatal("expected error for missing var-file")
	}
	if !strings.Contains(varErr.Error(), "${LIST_DIR}/missing.env") || strings.Contains(varErr.Error(), secret) {
		t.Fatalf("var-file error = %q", varErr.Error())
	}
}

func TestRunProfileFileNamesByOccurrence(t *testing.T) {
	root := setupDryRunProject(t, "", `profiles:
  scalar:
    input-file: "~/review.yaml"
    var-file: "$REVIEW_DIR/review.yaml"
  list:
    input-file: ["~/review.yaml", "$REVIEW_DIR/review.yaml"]
    var-file: ["$REVIEW_DIR/review.yaml", "${REVIEW_DIR}/review.yaml"]
`)
	home := filepath.Join(root, "home")
	t.Setenv("REVIEW_DIR", home)
	path := filepath.Join(home, "review.yaml")
	const tilde = "~/review.yaml"
	const env = "$REVIEW_DIR/review.yaml"

	for _, tc := range []struct {
		name, profile string
		args          []string
		inputNames    []string
		varName       string
	}{
		{"cross flag", "scalar", nil, []string{tilde}, env},
		{"repeated paths", "list", nil, []string{tilde, env}, env},
		{"CLI input", "scalar", []string{"--input-file", path}, []string{path}, env},
		{"CLI var", "scalar", []string{"--var-file", path}, []string{tilde}, path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := resolveProfileCommand(t, tc.profile, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			checkMissing := func(err error, want string) {
				t.Helper()
				var pe *fs.PathError
				if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pe) || pe.Path != want ||
					!strings.Contains(err.Error(), want) || (want != path && strings.Contains(err.Error(), home)) {
					t.Errorf("missing file error = %v, want configured name %q", err, want)
				}
			}
			_, err = readRunInputAssignments(nil, resolved.inputFiles, resolved.profilePathNames["input-file"])
			checkMissing(err, tc.inputNames[0])
			_, err = team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
			checkMissing(err, tc.varName)

			if err := os.WriteFile(path, []byte("note: example\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(path) })
			vars, err := team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
			if err != nil || vars["note"] != "example" {
				t.Fatalf("resolved vars = %v, err = %v", vars, err)
			}
			opts = resolved
			assignments, err := invocationRunInputAssignments()
			if err != nil || len(assignments) != len(tc.inputNames) {
				t.Fatalf("assignments = %v, err = %v", assignments, err)
			}
			for i, name := range tc.inputNames {
				if got := assignments[i].assignment.Location; got != name+":note" {
					t.Errorf("Location[%d] = %q, want %q", i, got, name+":note")
				}
			}
		})
	}
}

func TestRunProfileListCLIOverrideAndScopePrecedence(t *testing.T) {
	t.Run("CLI input-file replaces entire profile input-file list while keeping var-file list", func(t *testing.T) {
		root := setupDryRunProject(t, "", `profiles:
  p:
    team: review-preview
    input-file: ["${MISSING_INPUT_ENV}/a.yaml", null]
    var-file: [~/first.env, ~/second.env]
  broken-unselected:
    input-file: []
    model: [a, b]
`)
		if err := os.WriteFile(filepath.Join(root, "home", "first.env"), []byte("a=1\nshared=first\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "home", "second.env"), []byte("shared=second\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		resolved, err := resolveProfileCommand(t, "p", "--input-file", "cli-one.yaml", "--input-file", "cli-two.yaml")
		if err != nil {
			t.Fatalf("resolveProfileCommand: %v", err)
		}
		if !slices.Equal(resolved.inputFiles, []string{"cli-one.yaml", "cli-two.yaml"}) {
			t.Fatalf("inputFiles = %q", resolved.inputFiles)
		}
		wantVars := []string{
			filepath.Join(root, "home", "first.env"),
			filepath.Join(root, "home", "second.env"),
		}
		if !slices.Equal(resolved.varFiles, wantVars) {
			t.Fatalf("varFiles = %q, want %q", resolved.varFiles, wantVars)
		}
	})

	t.Run("CLI var-file replaces entire profile var-file list while keeping input-file list", func(t *testing.T) {
		root := setupDryRunProject(t, "", `profiles:
  p:
    team: review-preview
    input-file: [~/in-1.yaml, ~/in-2.yaml]
    var-file: []
`)
		resolved, err := resolveProfileCommand(t, "p", "--var-file", "cli-vars.env")
		if err != nil {
			t.Fatalf("resolveProfileCommand: %v", err)
		}
		wantInputs := []string{
			filepath.Join(root, "home", "in-1.yaml"),
			filepath.Join(root, "home", "in-2.yaml"),
		}
		if !slices.Equal(resolved.inputFiles, wantInputs) {
			t.Fatalf("inputFiles = %q, want %q", resolved.inputFiles, wantInputs)
		}
		if !slices.Equal(resolved.varFiles, []string{"cli-vars.env"}) {
			t.Fatalf("varFiles = %q", resolved.varFiles)
		}
	})

	t.Run("project profile replaces same-named global profile and reports project source on error", func(t *testing.T) {
		root := setupDryRunProject(t, `profiles:
  shared:
    input-file: ["${UNSET_GLOBAL}/g.yaml", null]
    var-file: []
`, `profiles:
  shared:
    input-file: [~/p1.yaml, ~/p2.yaml]
    var-file: [~/v1.env]
`)
		resolved, err := resolveProfileCommand(t, "shared")
		if err != nil {
			t.Fatalf("resolveProfileCommand: %v", err)
		}
		wantInputs := []string{
			filepath.Join(root, "home", "p1.yaml"),
			filepath.Join(root, "home", "p2.yaml"),
		}
		if !slices.Equal(resolved.inputFiles, wantInputs) {
			t.Fatalf("inputFiles = %q, want %q", resolved.inputFiles, wantInputs)
		}

		// When the winning project profile itself fails, the error reports project hufu.yaml.
		writeHufuYAML(t, filepath.Join(root, "project"), "profiles:\n  shared:\n    input-file: [~/p1.yaml, null]\n")
		_, err = resolveProfileCommand(t, "shared")
		if err == nil || !strings.Contains(err.Error(), "in hufu.yaml:") || !strings.Contains(err.Error(), "--input-file[2]") {
			t.Fatalf("error = %v, want project source and --input-file[2]", err)
		}
	})

	t.Run("global profile error reports global config path", func(t *testing.T) {
		root := setupDryRunProject(t, `profiles:
  global-only:
    var-file: [~/a.env, ""]
`, "")
		userCfg := filepath.Join(root, "home", ".config", "hufu", "hufu.yaml")
		_, err := resolveProfileCommand(t, "global-only")
		if err == nil || !strings.Contains(err.Error(), userCfg) || !strings.Contains(err.Error(), "--var-file[2]") {
			t.Fatalf("error = %v, want global path %q and --var-file[2]", err, userCfg)
		}
	})
}

func TestRunBinaryProfileListsAndConfigShowEndToEnd(t *testing.T) {
	binary := buildTestBinary(t)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	home := filepath.Join(root, "home")
	homeConfig := filepath.Join(home, ".config", "hufu")
	teamDir := filepath.Join(project, ".agent-teams", "review-preview")
	stateDir := filepath.Join(root, "state")
	for _, dir := range []string{filepath.Join(project, ".git"), homeConfig, teamDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte(profileInputPreviewTeamYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "analyst.md"), []byte("---\nname: analyst\nrole: worker\n---\nReview {@ .project_note @}.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeConfig, "in1.yaml"), []byte("pr.repo: kjelly/hufu\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeConfig, "in2.yaml"), []byte("pr.count: 8\npr.note: \"from-second-$HOME\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeConfig, "cli-in.yaml"), []byte("pr.repo: cli/repo\npr.count: 11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "base.env"), []byte("project_note=from-base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "override.yaml"), []byte("project_note: \"from-override\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeConfig, "hufu.yaml"), []byte(`profiles:
  shared:
    team: review-preview
    input-file: ["${MISSING_GLOBAL}/bad.yaml", null]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "hufu.yaml"), []byte(`profiles:
  shared:
    team: review-preview
    model: scalar-model
    input-file:
      - ${HOME}/.config/hufu/in1.yaml
      - ~/.config/hufu/in2.yaml
    var-file:
      - ~/base.env
      - ~/override.yaml
  broken:
    team: review-preview
    input-file: [in1.yaml, null]
`), 0o644); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "HUFU_STATE_HOME="+stateDir, "NO_COLOR=1")
	runBin := func(args ...string) (string, string, error) {
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Dir = project
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// 1. Valid offline dry-run with both lists active (and global broken same-named profile overridden).
	stdout, stderr, err := runBin("run", "--dry-run", "--profile", "shared", "--output", "json", "--", "task")
	if err != nil {
		t.Fatalf("dry-run shared failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var preview struct {
		DryRun            bool   `json:"dry_run"`
		ResolvedRunInputs []struct {
			Name     string          `json:"name"`
			Value    json.RawMessage `json:"value"`
			Evidence []struct {
				Location string `json:"location"`
			} `json:"evidence"`
		} `json:"resolved_run_inputs"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, stdout)
	}
	got := map[string]string{}
	locs := map[string]string{}
	for _, item := range preview.ResolvedRunInputs {
		got[item.Name] = string(item.Value)
		if len(item.Evidence) > 0 {
			locs[item.Name] = item.Evidence[0].Location
		}
	}
	if got["pr.repo"] != `"kjelly/hufu"` || got["pr.count"] != "8" || got["pr.note"] != `"from-second-$HOME"` {
		t.Fatalf("dry-run resolved_run_inputs = %v", got)
	}
	if locs["pr.repo"] != "${HOME}/.config/hufu/in1.yaml:pr.repo" || locs["pr.note"] != "~/.config/hufu/in2.yaml:pr.note" {
		t.Fatalf("dry-run locations = %v", locs)
	}

	// 2. CLI --input-file replaces broken profile input-file list as a whole.
	stdout, stderr, err = runBin("run", "--dry-run", "--profile", "broken", "--input-file", filepath.Join(homeConfig, "cli-in.yaml"), "--output", "json", "--", "task")
	if err != nil {
		t.Fatalf("dry-run CLI override failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}

	// 3. Invalid profile list fails clearly without --input-file override.
	_, stderr, err = runBin("run", "--dry-run", "--profile", "broken", "--", "task")
	if err == nil {
		t.Fatal("expected broken profile list to fail")
	}
	if !strings.Contains(stderr, `profile "broken" --input-file[2] in hufu.yaml`) {
		t.Fatalf("stderr = %q, want profile/flag/index/source", stderr)
	}

	// 4. config show preserves scalar strings vs list sequences in both JSON and YAML.
	stdout, stderr, err = runBin("config", "show", "--json", "shared")
	if err != nil {
		t.Fatalf("config show --json failed: %v\nstderr=%s", err, stderr)
	}
	var shownJSON map[string]any
	if err := json.Unmarshal([]byte(stdout), &shownJSON); err != nil {
		t.Fatalf("decode config show json: %v\n%s", err, stdout)
	}
	if shownJSON["model"] != "scalar-model" {
		t.Fatalf("json model = %#v", shownJSON["model"])
	}
	if inList, ok := shownJSON["input-file"].([]any); !ok || len(inList) != 2 {
		t.Fatalf("json input-file = %#v", shownJSON["input-file"])
	}

	stdout, stderr, err = runBin("config", "show", "shared")
	if err != nil {
		t.Fatalf("config show yaml failed: %v\nstderr=%s", err, stderr)
	}
	var shownYAML map[string]any
	if err := yaml.Unmarshal([]byte(stdout), &shownYAML); err != nil {
		t.Fatalf("decode config show yaml: %v\n%s", err, stdout)
	}
	if shownYAML["model"] != "scalar-model" {
		t.Fatalf("yaml model = %#v", shownYAML["model"])
	}
	if inList, ok := shownYAML["input-file"].([]any); !ok || len(inList) != 2 {
		t.Fatalf("yaml input-file = %#v", shownYAML["input-file"])
	}
}
