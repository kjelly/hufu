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

	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
)

const profileInputPreviewTeamYAML = `apiVersion: hufu.io/v1alpha1
kind: AgentTeam
metadata:
  name: review-preview
spec:
  worker-model: ollama/fixture-worker
  coordinator-model: ollama/fixture-coordinator
  sidecar-model: ollama/fixture-sidecar
  judge-model: ollama/fixture-judge
  vars:
    project_note: "team-default-${HOME}-~"
    team_only_note: "team-only-${HOME}-~"
  inputs:
    pr.repo:
      type: string
      required: true
    pr.count:
      type: integer
      required: true
    pr.note:
      type: string
      default: "literal ${HOME} and ~ in schema"
  action-providers:
    echo-literal:
      command: ["/bin/echo", "$HOME", "~"]
`

func writeProfileFixtureTeam(t *testing.T, root, name, teamYAML string) *team.TeamRegistry {
	t.Helper()
	teamSearch := filepath.Join(root, "teams")
	teamDir := filepath.Join(teamSearch, name)
	if err := os.MkdirAll(teamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte(teamYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "analyst.md"), []byte("---\nname: analyst\nrole: worker\n---\nReview {@ .project_note @}.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	registry := team.NewTeamRegistry([]string{teamSearch})
	if err := registry.Discover(); err != nil {
		t.Fatal(err)
	}
	return registry
}

func resolveProfileCommand(t *testing.T, profileName string, args ...string) (runOptions, error) {
	t.Helper()
	opts = runOptions{profileName: profileName}
	command, options := newRunCommandWithOptions()
	command.SetErr(new(bytes.Buffer))
	if err := command.ParseFlags(append(slices.Clone(args), "task")); err != nil {
		t.Fatal(err)
	}
	return resolveCanonicalRunOptions(command, options)
}

func TestRunProfileExpandsInputFileToIdenticalTypedInputs(t *testing.T) {
	const inputPayload = "pr.repo: kjelly/hufu\npr.count: 5\npr.note: \"$HOME/unchanged\"\n"
	paths := []struct {
		name      string
		inputPath string
	}{
		{name: "tilde slash", inputPath: "~/.config/hufu/pr-review-a.yaml"},
		{name: "bare $HOME", inputPath: "$HOME/.config/hufu/pr-review-a.yaml"},
		{name: "braced ${HOME}", inputPath: "${HOME}/.config/hufu/pr-review-a.yaml"},
	}

	var wantInputs []team.ResolvedRunInput
	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			root := setupDryRunProject(t, "", "profiles:\n  pr-review-a:\n    team: review-preview\n    input-file: "+tc.inputPath+"\n")
			homeConfigDir := filepath.Join(root, "home", ".config", "hufu")
			if err := os.WriteFile(filepath.Join(homeConfigDir, "pr-review-a.yaml"), []byte(inputPayload), 0o644); err != nil {
				t.Fatal(err)
			}
			registry := writeProfileFixtureTeam(t, root, "review-preview", profileInputPreviewTeamYAML)

			resolved, err := resolveProfileCommand(t, "pr-review-a")
			if err != nil {
				t.Fatalf("resolveCanonicalRunOptions: %v", err)
			}
			opts = resolved
			wantAbs := filepath.Join(homeConfigDir, "pr-review-a.yaml")
			if !slices.Equal(opts.inputFiles, []string{wantAbs}) {
				t.Fatalf("inputFiles = %q, want [%q]", opts.inputFiles, wantAbs)
			}

			tcLoaded, err := loadTeamByName(t.Context(), "review-preview", registry, "", "", nil, nil, nil, false, false)
			if err != nil {
				t.Fatalf("loadTeamByName: %v", err)
			}
			t.Cleanup(func() { _ = tcLoaded.Close() })

			if err := configureRunInputAssignments(map[string]*teamContext{"review-preview": tcLoaded}); err != nil {
				t.Fatalf("configureRunInputAssignments: %v", err)
			}
			dryResult, err := tcLoaded.coordinator.DryRun(t.Context(), "review $HOME")
			if err != nil {
				t.Fatalf("DryRun: %v", err)
			}
			if dryResult.ResolvedRunInputs == nil || len(dryResult.ResolvedRunInputs.Inputs) != 3 {
				t.Fatalf("resolved inputs = %#v, want 3 entries", dryResult.ResolvedRunInputs)
			}
			if wantInputs == nil {
				wantInputs = dryResult.ResolvedRunInputs.Inputs
			} else if len(dryResult.ResolvedRunInputs.Inputs) != len(wantInputs) {
				t.Fatalf("input count mismatch: got %d, want %d", len(dryResult.ResolvedRunInputs.Inputs), len(wantInputs))
			} else {
				for i := range wantInputs {
					got := dryResult.ResolvedRunInputs.Inputs[i]
					want := wantInputs[i]
					if got.Name != want.Name || string(got.CanonicalValue) != string(want.CanonicalValue) {
						t.Fatalf("input[%d] = %+v, want %+v", i, got, want)
					}
				}
			}
		})
	}
}

func TestRunProfileExpandsScalarInputAndVarFilesWithSpacesAndEscapes(t *testing.T) {
	root := setupDryRunProject(t, "", `profiles:
  spaced:
    team: review-preview
    input-file: "~/space dir/first inputs.yaml"
    var-file: "${CFG_DIR}/cost$$100 vars.env"
`)
	spaceDir := filepath.Join(root, "home", "space dir")
	cfgDir := filepath.Join(root, "cfg dir")
	for _, dir := range []string{spaceDir, cfgDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CFG_DIR", cfgDir)

	if err := os.WriteFile(filepath.Join(spaceDir, "first inputs.yaml"), []byte("pr.repo: kjelly/hufu\npr.count: 2\npr.note: \"literal ${HOME} and ~\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "cost$100 vars.env"), []byte("project_note=from-cost-env\nshared=file\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, err := resolveProfileCommand(t, "spaced", "--var", "cli=wins")
	if err != nil {
		t.Fatalf("resolveCanonicalRunOptions: %v", err)
	}
	wantInputFiles := []string{filepath.Join(spaceDir, "first inputs.yaml")}
	if !slices.Equal(resolved.inputFiles, wantInputFiles) {
		t.Fatalf("inputFiles = %q, want %q", resolved.inputFiles, wantInputFiles)
	}
	wantVarFiles := []string{filepath.Join(cfgDir, "cost$100 vars.env")}
	if !slices.Equal(resolved.varFiles, wantVarFiles) {
		t.Fatalf("varFiles = %q, want %q", resolved.varFiles, wantVarFiles)
	}

	vars, err := team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
	if err != nil {
		t.Fatalf("ResolveVars: %v", err)
	}
	if vars["project_note"] != "from-cost-env" || vars["shared"] != "file" || vars["cli"] != "wins" {
		t.Fatalf("vars = %v", vars)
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
	got := map[string]string{}
	for _, item := range dryResult.ResolvedRunInputs.Inputs {
		got[item.Name] = string(item.CanonicalValue)
	}
	if got["pr.repo"] != `"kjelly/hufu"` || got["pr.count"] != "2" || got["pr.note"] != `"literal ${HOME} and ~"` {
		t.Fatalf("resolved inputs = %v", got)
	}
}

// A profile key with no value decodes to the empty string, as it did before
// list values existed: its flag receives that value and validates it, unless
// an explicit CLI flag wins first.
func TestRunProfileBlankScalarReachesItsFlagUnlessOverriddenByCLI(t *testing.T) {
	tests := []struct {
		name         string
		profile      string
		args         []string
		wantErr      string
		wantDryRun   bool
		wantVarFiles []string
	}{
		{name: "blank dry-run fails closed", profile: "dry-run:", wantErr: "--dry-run"},
		{name: "true", profile: `dry-run: "true"`, wantDryRun: true},
		{name: "blank dry-run overridden true", profile: "dry-run:", args: []string{"--dry-run"}, wantDryRun: true},
		{name: "blank dry-run overridden false", profile: "dry-run:", args: []string{"--dry-run=false"}},
		{name: "blank var-file fails closed", profile: "var-file:", wantErr: "--var-file"},
		{name: "blank var-file overridden", profile: "var-file:", args: []string{"--var-file", "cli-vars.env"}, wantVarFiles: []string{"cli-vars.env"}},
		{name: "blank worker-model fails closed", profile: "worker-model:", wantErr: "--worker-model"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupDryRunProject(t, "", "profiles:\n  blank:\n    "+tt.profile+"\n")
			resolved, err := resolveProfileCommand(t, "blank", tt.args...)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to name %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveProfileCommand: %v", err)
			}
			if resolved.dryRun != tt.wantDryRun {
				t.Fatalf("dry-run = %v, want %v", resolved.dryRun, tt.wantDryRun)
			}
			if !slices.Equal(resolved.varFiles, tt.wantVarFiles) {
				t.Fatalf("var-file = %q, want %q", resolved.varFiles, tt.wantVarFiles)
			}
		})
	}
}

func TestRunProfileRelativePathAndNonPrefixTildePreserved(t *testing.T) {
	root := setupDryRunProject(t, `profiles:
  user-profile:
    team: review-preview
    input-file: ./project-inputs.yaml
    var-file: ~otheruser/vars.env
  inner-tilde:
    team: review-preview
    var-file: dir/~/vars.env
`, "")
	projectDir := filepath.Join(root, "project")
	if err := os.WriteFile(filepath.Join(projectDir, "project-inputs.yaml"), []byte("pr.repo: kjelly/hufu\npr.count: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, err := resolveProfileCommand(t, "user-profile")
	if err != nil {
		t.Fatalf("resolveCanonicalRunOptions: %v", err)
	}
	if !slices.Equal(resolved.inputFiles, []string{"./project-inputs.yaml"}) {
		t.Fatalf("inputFiles = %q, want [./project-inputs.yaml]", resolved.inputFiles)
	}
	if !slices.Equal(resolved.varFiles, []string{"~otheruser/vars.env"}) {
		t.Fatalf("varFiles = %q, want literal non-prefix tilde path", resolved.varFiles)
	}

	innerResolved, err := resolveProfileCommand(t, "inner-tilde")
	if err != nil {
		t.Fatalf("resolveCanonicalRunOptions(inner-tilde): %v", err)
	}
	if !slices.Equal(innerResolved.varFiles, []string{"dir/~/vars.env"}) {
		t.Fatalf("inner varFiles = %q, want [dir/~/vars.env]", innerResolved.varFiles)
	}

	assignments, err := readRunInputAssignments(nil, resolved.inputFiles, resolved.profilePathNames["input-file"])
	if err != nil {
		t.Fatalf("readRunInputAssignments(relative): %v", err)
	}
	if len(assignments) != 2 || assignments[0].assignment.Name != "pr.count" || assignments[1].assignment.Name != "pr.repo" {
		t.Fatalf("assignments = %#v", assignments)
	}
}

func TestRunProfileExpansionSelectionAndCLIOverride(t *testing.T) {
	const homeYAML = `profiles:
  shared:
    input-file: $UNSET_GLOBAL_INPUT/in.yaml
  unused-global:
    input-file: $UNSET_UNUSED_GLOBAL/in.yaml
`
	const projectYAML = `profiles:
  shared:
    input-file: ${PROJECT_DIR}/shared.yaml
  overridden:
    team: review-preview
    input-file: $UNSET_PROFILE_INPUT/in.yaml
    var-file: $UNSET_PROFILE_VAR/vars.env
  partial-input-override:
    team: review-preview
    input-file: $UNSET_PROFILE_INPUT/in.yaml
    var-file: ${CFG_DIR}/profile-vars.env
  partial-var-override:
    team: review-preview
    input-file: ${CFG_DIR}/profile-inputs.yaml
    var-file: $UNSET_PROFILE_VAR/vars.env
  unused-project:
    var-file: $UNSET_UNUSED_PROJECT/vars.env
`
	root := setupDryRunProject(t, homeYAML, projectYAML)
	projectDir := filepath.Join(root, "project")
	cfgDir := filepath.Join(root, "cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROJECT_DIR", projectDir)
	t.Setenv("CFG_DIR", cfgDir)

	if err := os.WriteFile(filepath.Join(projectDir, "cli-in-1.yaml"), []byte("pr.repo: kjelly/hufu\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "cli-in-2.yaml"), []byte("pr.count: 7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "cli-vars-1.env"), []byte("project_note=from-first\nshared=first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "cli-vars-2.env"), []byte("shared=second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "profile-vars.env"), []byte("project_note=from-profile-var\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "profile-inputs.yaml"), []byte("pr.repo: kjelly/from-profile\npr.count: 9\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("unselected profiles with unset vars do not fail", func(t *testing.T) {
		resolved, err := resolveProfileCommand(t, "shared")
		if err != nil {
			t.Fatalf("resolveCanonicalRunOptions(shared): %v", err)
		}
		if !slices.Equal(resolved.inputFiles, []string{filepath.Join(projectDir, "shared.yaml")}) {
			t.Fatalf("inputFiles = %q", resolved.inputFiles)
		}
	})

	t.Run("no profile ignores unset vars in profiles", func(t *testing.T) {
		if _, err := resolveProfileCommand(t, ""); err != nil {
			t.Fatalf("resolveCanonicalRunOptions(no profile): %v", err)
		}
	})

	t.Run("repeated CLI flags replace profile without expanding profile values", func(t *testing.T) {
		resolved, err := resolveProfileCommand(t, "overridden",
			"--input-file", "cli-in-1.yaml", "--input-file", "cli-in-2.yaml",
			"--var-file", "cli-vars-1.env", "--var-file", "cli-vars-2.env",
		)
		if err != nil {
			t.Fatalf("resolveCanonicalRunOptions(cli override): %v", err)
		}
		if !slices.Equal(resolved.inputFiles, []string{"cli-in-1.yaml", "cli-in-2.yaml"}) ||
			!slices.Equal(resolved.varFiles, []string{"cli-vars-1.env", "cli-vars-2.env"}) {
			t.Fatalf("CLI override lost: input=%q var=%q", resolved.inputFiles, resolved.varFiles)
		}
		vars, err := team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
		if err != nil {
			t.Fatalf("ResolveVars: %v", err)
		}
		if vars["project_note"] != "from-first" || vars["shared"] != "second" {
			t.Fatalf("vars = %v, want later --var-file to override shared key", vars)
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
		got := map[string]string{}
		for _, item := range dryResult.ResolvedRunInputs.Inputs {
			got[item.Name] = string(item.CanonicalValue)
		}
		if got["pr.repo"] != `"kjelly/hufu"` || got["pr.count"] != "7" {
			t.Fatalf("resolved inputs = %v, want both CLI input files", got)
		}
	})

	t.Run("overriding only input-file still expands profile var-file", func(t *testing.T) {
		resolved, err := resolveProfileCommand(t, "partial-input-override",
			"--input-file", "cli-in-1.yaml", "--input-file", "cli-in-2.yaml",
		)
		if err != nil {
			t.Fatalf("resolveCanonicalRunOptions(partial input): %v", err)
		}
		if !slices.Equal(resolved.inputFiles, []string{"cli-in-1.yaml", "cli-in-2.yaml"}) {
			t.Fatalf("inputFiles = %q", resolved.inputFiles)
		}
		if !slices.Equal(resolved.varFiles, []string{filepath.Join(cfgDir, "profile-vars.env")}) {
			t.Fatalf("varFiles = %q", resolved.varFiles)
		}
		vars, err := team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
		if err != nil {
			t.Fatalf("ResolveVars: %v", err)
		}
		if vars["project_note"] != "from-profile-var" {
			t.Fatalf("vars = %v", vars)
		}
	})

	t.Run("overriding only var-file still expands profile input-file", func(t *testing.T) {
		resolved, err := resolveProfileCommand(t, "partial-var-override",
			"--var-file", "cli-vars-1.env", "--var-file", "cli-vars-2.env",
		)
		if err != nil {
			t.Fatalf("resolveCanonicalRunOptions(partial var): %v", err)
		}
		if !slices.Equal(resolved.inputFiles, []string{filepath.Join(cfgDir, "profile-inputs.yaml")}) {
			t.Fatalf("inputFiles = %q", resolved.inputFiles)
		}
		if !slices.Equal(resolved.varFiles, []string{"cli-vars-1.env", "cli-vars-2.env"}) {
			t.Fatalf("varFiles = %q", resolved.varFiles)
		}
	})
}

func TestRunProfileFileErrorsAfterExpansionNameConfiguredValue(t *testing.T) {
	const secret = "secret-token-value-must-not-appear"
	// The variable is a real directory, so the files behind it can be read.
	dir := filepath.Join(t.TempDir(), secret)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEW_TOKEN", dir)
	expanded := func(file string) string { return filepath.Join(dir, file) }
	for file, content := range map[string]string{
		"broken.yaml":       "key: [unclosed",
		"broken-input.yaml": "key: [unclosed",
		"ok-input.yaml":     "pr.repo: kjelly/hufu\n",
	} {
		if err := os.WriteFile(expanded(file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	readInputs := func(opts runOptions) error {
		_, err := readRunInputAssignments(nil, opts.inputFiles, opts.profilePathNames["input-file"])
		return err
	}
	readVars := func(opts runOptions) error {
		_, err := team.ResolveVars(opts.varFiles, opts.varFlags, opts.profilePathNames["var-file"])
		return err
	}
	tests := []struct {
		name        string
		profile     string
		args        []string
		wantMessage string
		notExist    bool
		read        func(runOptions) error
	}{
		{
			name:        "profile input file missing",
			profile:     "    input-file: $REVIEW_TOKEN/missing.yaml\n",
			wantMessage: `read --input-file "$REVIEW_TOKEN/missing.yaml": open $REVIEW_TOKEN/missing.yaml`,
			notExist:    true,
			read:        readInputs,
		},
		{
			name:        "profile input file malformed",
			profile:     "    input-file: $REVIEW_TOKEN/broken-input.yaml\n",
			wantMessage: `decode --input-file "$REVIEW_TOKEN/broken-input.yaml" as JSON or YAML`,
			read:        readInputs,
		},
		{
			name:        "profile var file missing",
			profile:     "    var-file: $REVIEW_TOKEN/missing.env\n",
			wantMessage: "failed to read var file $REVIEW_TOKEN/missing.env: open $REVIEW_TOKEN/missing.env",
			notExist:    true,
			read:        readVars,
		},
		{
			name:        "profile var file malformed",
			profile:     "    var-file: $REVIEW_TOKEN/broken.yaml\n",
			wantMessage: "failed to parse YAML $REVIEW_TOKEN/broken.yaml",
			read:        readVars,
		},
		{
			name:        "CLI input file keeps its path",
			profile:     "    input-file: $REVIEW_TOKEN/missing.yaml\n",
			args:        []string{"--input-file", "cli-in.yaml"},
			wantMessage: `read --input-file "cli-in.yaml": open cli-in.yaml`,
			notExist:    true,
			read:        readInputs,
		},
		{
			name:        "CLI var file keeps its path",
			profile:     "    var-file: $REVIEW_TOKEN/missing.env\n",
			args:        []string{"--var-file", "cli-vars.env"},
			wantMessage: "failed to read var file cli-vars.env: open cli-vars.env",
			notExist:    true,
			read:        readVars,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupDryRunProject(t, "", "profiles:\n  leak:\n"+tt.profile)
			resolved, err := resolveProfileCommand(t, "leak", tt.args...)
			if err != nil {
				t.Fatalf("resolveCanonicalRunOptions: %v", err)
			}
			err = tt.read(resolved)
			if err == nil {
				t.Fatal("file error: nil, want an error")
			}
			if got := err.Error(); !strings.Contains(got, tt.wantMessage) || strings.Contains(got, secret) {
				t.Errorf("file error = %q, want it to contain %q and not the expanded value", got, tt.wantMessage)
			}
			if tt.notExist && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("file error %q does not match fs.ErrNotExist", err)
			}
		})
	}

	// A file that is read successfully is evidenced by its configured value.
	setupDryRunProject(t, "", "profiles:\n  leak:\n    input-file: $REVIEW_TOKEN/ok-input.yaml\n")
	resolved, err := resolveProfileCommand(t, "leak")
	if err != nil {
		t.Fatalf("resolveCanonicalRunOptions: %v", err)
	}
	assignments, err := readRunInputAssignments(nil, resolved.inputFiles, resolved.profilePathNames["input-file"])
	if err != nil {
		t.Fatalf("readRunInputAssignments: %v", err)
	}
	if len(assignments) != 1 || assignments[0].assignment.Location != "$REVIEW_TOKEN/ok-input.yaml:pr.repo" {
		t.Fatalf("locations = %+v, want the configured value", assignments)
	}
}

func TestRunProfilePathExpansionErrorsFailClosedWithoutLeakingValues(t *testing.T) {
	const secret = "secret-token-value-must-not-appear"
	t.Setenv("SECRET_PREFIX", secret)
	t.Setenv("EMPTY_VAR", "")

	tests := []struct {
		name      string
		profile   string
		unsetHome bool
		wantField string
		wantMsg   string
	}{
		{
			name:      "missing var in input-file",
			profile:   "    input-file: $SECRET_PREFIX/$UNSET_INPUT_VAR/in.yaml\n",
			wantField: "--input-file",
			wantMsg:   "$UNSET_INPUT_VAR is not set",
		},
		{
			name:      "empty var in var-file",
			profile:   "    var-file: ${EMPTY_VAR}/vars.yaml\n",
			wantField: "--var-file",
			wantMsg:   "$EMPTY_VAR is empty",
		},
		{
			name:      "missing home for tilde",
			profile:   "    input-file: ~/in.yaml\n",
			unsetHome: true,
			wantField: "--input-file",
			wantMsg:   "cannot resolve home directory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupDryRunProject(t, "", "profiles:\n  broken:\n"+tt.profile)
			if tt.unsetHome {
				t.Setenv("HOME", "")
			}
			_, err := resolveProfileCommand(t, "broken")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			msg := err.Error()
			if !strings.Contains(msg, `profile "broken"`) || !strings.Contains(msg, tt.wantField) || !strings.Contains(msg, tt.wantMsg) {
				t.Fatalf("error = %q, want profile/field/%q", msg, tt.wantMsg)
			}
			if strings.Contains(msg, secret) {
				t.Fatalf("error leaked secret env value: %q", msg)
			}
		})
	}
}

func TestRunProfileMixedYAMLMaintainsNonPathLiteralsAndPathSafety(t *testing.T) {
	root := setupDryRunProject(t, "", `model: literal-$HOME-model
vars:
  greeting: "hello ${HOME} ~ $$"
hooks:
  after_llm_step: "echo $HOME ~"
profiles:
  mixed:
    team: review-preview
    model: "ollama/${HOME}-unchanged"
    var: "prompt_var=$HOME/~"
    input: "pr.note=$HOME/from-cli-input-~"
    input-file: ${CFG_DIR}/inputs.yaml
    var-file: ~/vars.yaml
`)
	cfgDir := filepath.Join(root, "cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CFG_DIR", cfgDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "inputs.yaml"), []byte("pr.repo: \"org/$HOME\"\npr.count: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "home", "vars.yaml"), []byte("project_note: \"from-var-${HOME}-~\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, err := resolveProfileCommand(t, "mixed")
	if err != nil {
		t.Fatalf("resolveCanonicalRunOptions: %v", err)
	}
	if resolved.modelOverride != "ollama/${HOME}-unchanged" {
		t.Fatalf("non-path model flag expanded unexpectedly: %q", resolved.modelOverride)
	}
	if !slices.Equal(resolved.varFlags, []string{"prompt_var=$HOME/~"}) {
		t.Fatalf("non-path var flag expanded unexpectedly: %q", resolved.varFlags)
	}
	if !slices.Equal(resolved.inputFlags, []string{"pr.note=$HOME/from-cli-input-~"}) {
		t.Fatalf("non-path input flag expanded unexpectedly: %q", resolved.inputFlags)
	}

	vars, err := team.ResolveVars(resolved.varFiles, resolved.varFlags, resolved.profilePathNames["var-file"])
	if err != nil {
		t.Fatalf("ResolveVars: %v", err)
	}
	if vars["project_note"] != "from-var-${HOME}-~" || vars["prompt_var"] != "$HOME/~" {
		t.Fatalf("var values changed unexpectedly: %v", vars)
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

	const rawPrompt = "inspect $HOME and ${HOME} and ~"
	dryResult, err := tcLoaded.coordinator.DryRun(t.Context(), rawPrompt)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if dryResult.UserPrompt != rawPrompt {
		t.Fatalf("prompt = %q, want %q", dryResult.UserPrompt, rawPrompt)
	}
	if got := config.LoadConfig().GetVars()["greeting"]; got != "hello ${HOME} ~ $$" {
		t.Fatalf("hufu.yaml vars mutated: %q", got)
	}
	if got := config.LoadConfig().GetHooks()["after_llm_step"]; got != "echo $HOME ~" {
		t.Fatalf("hufu.yaml hooks mutated: %q", got)
	}
	if got := tcLoaded.session.Config.Vars["team_only_note"]; got != "team-only-${HOME}-~" {
		t.Fatalf("team.yaml vars mutated: %q", got)
	}
	if got := tcLoaded.session.Config.Vars["project_note"]; got != "from-var-${HOME}-~" {
		t.Fatalf("var-file merged value mutated: %q", got)
	}
	if got := tcLoaded.session.Config.ActionProviders["echo-literal"].Command; !slices.Equal(got, []string{"/bin/echo", "$HOME", "~"}) {
		t.Fatalf("action-provider command mutated: %q", got)
	}
	var prNoteDefault string
	for _, def := range tcLoaded.session.RunInputDefinitions {
		if def.Name == "pr.note" {
			prNoteDefault = string(def.Default)
			break
		}
	}
	if prNoteDefault != `"literal ${HOME} and ~ in schema"` {
		t.Fatalf("input schema default mutated: %q", prNoteDefault)
	}
	gotInputs := map[string]string{}
	for _, item := range dryResult.ResolvedRunInputs.Inputs {
		gotInputs[item.Name] = string(item.CanonicalValue)
	}
	if gotInputs["pr.repo"] != `"org/$HOME"` || gotInputs["pr.note"] != `"$HOME/from-cli-input-~"` {
		t.Fatalf("input values mutated: %v", gotInputs)
	}

	// Existing path authorization boundaries remain enforced.
	configured, err := configuredAllowedPaths(tcLoaded.session, config.LoadConfig())
	if err != nil {
		t.Fatal(err)
	}
	allowedPaths := buildAllowedPaths(tcLoaded.session, registry, configured)
	outside := filepath.Join(t.TempDir(), "outside-secret.txt")
	if tools.IsPathAllowed(outside, allowedPaths) {
		t.Fatalf("IsPathAllowed(%q) = true, want false outside project/allowed-paths", outside)
	}
}

func TestRunBinaryProfileDryRunEndToEnd(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(homeConfig, "pr-review-a.yaml"), []byte("pr.repo: kjelly/hufu\npr.count: 4\npr.note: \"$HOME/literal\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "vars.yaml"), []byte("project_note: \"ready-$HOME\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "hufu.yaml"), []byte(`profiles:
  pr-review-a:
    team: review-preview
    input-file: ${HOME}/.config/hufu/pr-review-a.yaml
    var-file: ~/vars.yaml
`), 0o644); err != nil {
		t.Fatal(err)
	}

	const prompt = "review $HOME and ~"
	cmd := exec.CommandContext(t.Context(), binary, "run", "--dry-run", "--profile", "pr-review-a", "--output", "json", "--", prompt)
	cmd.Dir = project
	cmd.Env = append(cmd.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "HUFU_STATE_HOME="+stateDir, "NO_COLOR=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("hufu run --dry-run failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}

	var preview struct {
		DryRun            bool   `json:"dry_run"`
		Team              string `json:"team"`
		Prompt            string `json:"prompt"`
		ResolvedRunInputs []struct {
			Name           string          `json:"name"`
			CanonicalValue json.RawMessage `json:"canonical_value"`
		} `json:"resolved_run_inputs"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &preview); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, stdout.String())
	}
	if !preview.DryRun || preview.Team != "review-preview" || preview.Prompt != prompt {
		t.Fatalf("preview = %+v", preview)
	}
	if len(preview.ResolvedRunInputs) != 3 {
		t.Fatalf("resolved_run_inputs = %+v, want 3 items", preview.ResolvedRunInputs)
	}
}
