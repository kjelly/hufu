package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/kjelly/hufu/internal/team"
)

func TestReadRunInputAssignmentsParsesQualifiedCLIAndFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inputs.yaml")
	if err := os.WriteFile(path, []byte("demo::enabled: true\nreview.count: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assignments, err := readRunInputAssignments([]string{`demo::review.scope={"kind":"last_n","count":10}`}, []string{path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(assignments) != 3 {
		t.Fatalf("assignments = %#v", assignments)
	}
	if assignments[0].teamName != "demo" || assignments[0].assignment.Name != "review.scope" || assignments[0].assignment.Source != team.RunInputSourceCLI {
		t.Fatalf("CLI assignment = %#v", assignments[0])
	}
	if assignments[1].teamName != "demo" || assignments[1].assignment.Name != "enabled" || assignments[1].assignment.Source != team.RunInputSourceFile {
		t.Fatalf("qualified file assignment = %#v", assignments[1])
	}
	if assignments[2].teamName != "" || assignments[2].assignment.Name != "review.count" {
		t.Fatalf("unqualified file assignment = %#v", assignments[2])
	}
}

func TestConfigureRunInputAssignmentsRequiresQualificationForMultipleTeams(t *testing.T) {
	saved := opts
	t.Cleanup(func() { opts = saved })
	opts.inputFlags = []string{"value=1"}
	err := configureRunInputAssignments(map[string]*teamContext{"one": {}, "two": {}})
	if err == nil || err.Error() != `input_team_ambiguous: unqualified input "value" does not uniquely match one selected team` {
		t.Fatalf("error = %v", err)
	}
}

func TestConfigureRunInputAssignmentsInfersUniqueDeclaringTeam(t *testing.T) {
	saved := opts
	t.Cleanup(func() { opts = saved })
	opts.inputFlags = []string{"value=1"}
	first := &teamContext{session: &team.TeamSession{RunInputDefinitions: []team.RunInputDefinition{{Name: "value", Schema: team.RunInputSchema{Type: "integer"}}}}, coordinator: new(team.Coordinator)}
	second := &teamContext{session: &team.TeamSession{}, coordinator: new(team.Coordinator)}
	if err := configureRunInputAssignments(map[string]*teamContext{"one": first, "two": second}); err != nil {
		t.Fatal(err)
	}
}

func TestConfigureRunInputAssignmentsRejectsUnknownQualifiedTeam(t *testing.T) {
	saved := opts
	t.Cleanup(func() { opts = saved })
	opts.inputFlags = []string{"other::value=1"}
	if err := configureRunInputAssignments(map[string]*teamContext{"demo": {}}); err == nil {
		t.Fatal("unknown qualified team was accepted")
	}
}

func TestRootCommandRegistersTypedInputFlagsAndClarifiesVar(t *testing.T) {
	command := newRootCommand()
	for _, name := range []string{"input", "input-file"} {
		if command.Flags().Lookup(name) == nil {
			t.Fatalf("root command omitted --%s", name)
		}
	}
	if usage := command.Flags().Lookup("var").Usage; usage == "" || !containsAll(usage, "template", "does not provide typed execution semantics") {
		t.Fatalf("--var usage = %q", usage)
	}
}

func containsAll(value string, fragments ...string) bool {
	for _, fragment := range fragments {
		if !strings.Contains(value, fragment) {
			return false
		}
	}
	return true
}

// Policy admission and typed input resolution read the same single parse of
// --input-file, so a one-shot source works and a file edited between the two
// steps cannot make the typed value disagree with the admitted models.
func TestRunInputFileIsReadOncePerInvocation(t *testing.T) {
	session := &team.TeamSession{RunInputDefinitions: []team.RunInputDefinition{{
		Name: "pr.review-models", ModelRoutes: true,
		Schema: team.RunInputSchema{Type: "array", Items: &team.RunInputSchema{Type: "string"}},
	}}}
	const admitted = `{"pr.review-models":["ollama/primary","ollama/secondary"]}`
	for _, tc := range []struct {
		name string
		// source returns the --input-file path and runs after policy admission.
		source func(t *testing.T) (path string, afterAdmission func())
	}{
		{
			name: "one-shot pipe",
			source: func(t *testing.T) (string, func()) {
				if runtime.GOOS != "linux" {
					t.Skip("reopening /dev/fd of a drained pipe is Linux-specific")
				}
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = reader.Close() })
				if _, err := writer.WriteString(admitted); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("/dev/fd/%d", reader.Fd()), func() {}
			},
		},
		{
			name: "file rewritten after admission",
			source: func(t *testing.T) (string, func()) {
				path := filepath.Join(t.TempDir(), "inputs.json")
				if err := os.WriteFile(path, []byte(admitted), 0o600); err != nil {
					t.Fatal(err)
				}
				return path, func() {
					if err := os.WriteFile(path, []byte(`{"pr.review-models":["ollama/other"]}`), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := opts
			t.Cleanup(func() { opts = saved })
			opts = runOptions{}
			path, afterAdmission := tc.source(t)
			command, options := newRunCommandWithOptions()
			if err := command.ParseFlags([]string{"-i", "@" + path}); err != nil {
				t.Fatal(err)
			}
			opts.inputFiles = options.inputFiles
			opts.inputFlags = options.inputs

			routes, err := runInputModelRouteAssignments("hufu-pr", session)
			if err != nil {
				t.Fatalf("policy admission read: %v", err)
			}
			afterAdmission()
			if err := configureRunInputAssignments(map[string]*teamContext{"hufu-pr": {session: session}}); err != nil {
				t.Fatalf("typed input read: %v", err)
			}
			typed, err := invocationRunInputAssignments()
			if err != nil {
				t.Fatal(err)
			}
			want := `["ollama/primary","ollama/secondary"]`
			if len(routes) != 1 || string(routes[0].RawValue) != want {
				t.Fatalf("admitted assignments = %#v, want %s", routes, want)
			}
			if len(typed) != 1 || typed[0].assignment.Name != "pr.review-models" || string(typed[0].assignment.RawValue) != want {
				t.Fatalf("typed assignments = %#v, want the admitted value %s", typed, want)
			}
		})
	}
}

func TestRunBinaryTypedInputAliases(t *testing.T) {
	binary := buildTestBinary(t)
	var calls atomic.Int64
	server := newContractTextServer(t, &calls)
	t.Cleanup(server.Close)
	setupDryRunProject(t, "", `default-profile: local
profiles:
  local:
    team: demo
    route: fast
    output: json
    input-file: [missing.yaml]
    provider-url: `+server.URL+"/v1\n")
	dir := filepath.Join(".agent-teams", "demo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `name: demo
model: test
context-window: 32768
max-rounds: 2
timeout: 10
acceptance: {commands: ["true"]}
inputs:
  replicas: {type: integer, required: true}
  env: {type: string, required: true}
`
	if err := os.WriteFile(filepath.Join(dir, "team.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(fileFlag, valueFlag string) ([]byte, string, error) {
		t.Setenv("HUFU_STATE_HOME", t.TempDir())
		cmd := exec.CommandContext(t.Context(), binary, "run", fileFlag, "@vars.yaml", valueFlag, "env=staging", "執行任務")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		data, err := cmd.Output()
		return data, stderr.String(), err
	}
	if err := os.WriteFile("vars.yaml", []byte("replicas: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][2]string{{"-i", "-i"}, {"--input", "-i"}, {"-i", "--input"}, {"--input", "--input"}} {
		data, diagnostic, err := run(flags[0], flags[1])
		if err != nil {
			t.Fatalf("%v: %v: %s", flags, err, diagnostic)
		}
		var out jsonRunOutput
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Teams) != 1 || len(out.Teams[0].Tasks) != 1 || out.Teams[0].Tasks[0].Desc != "執行任務" || out.Teams[0].RunInputs == nil {
			t.Fatalf("unexpected team result: %s", data)
		}
		got := map[string]team.ResolvedRunInput{}
		for _, input := range out.Teams[0].RunInputs.Inputs {
			got[input.Name] = input
		}
		if string(got["replicas"].CanonicalValue) != "3" || got["replicas"].Source != team.RunInputSourceFile ||
			string(got["env"].CanonicalValue) != `"staging"` || got["env"].Source != team.RunInputSourceCLI {
			t.Fatalf("inputs = %+v", got)
		}
	}
	if err := os.WriteFile("vars.yaml", []byte("replicas: 3\nenv: production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	data, diagnostic, err := run("-i", "-i")
	if err == nil || !strings.Contains(string(data)+diagnostic, "input_explicit_conflict") || calls.Load() != before {
		t.Fatalf("conflict: %v, calls %d -> %d: %s %s", err, before, calls.Load(), data, diagnostic)
	}
}

func TestRunInputFlagForms(t *testing.T) {
	saved := opts
	t.Cleanup(func() { opts = saved })
	for _, cmd := range []*cobra.Command{newRootCommand(), newRunCommand(), newDecideCommand(), replCmd, resumeCmd} {
		if flag := cmd.Flags().Lookup("input"); flag == nil || flag.Shorthand != "i" || !strings.Contains(flag.Usage, "@file") {
			t.Errorf("%s: unexpected input flag: %v", cmd.Name(), flag)
		}
	}
	setupDryRunProject(t, "", "profiles:\n  local:\n    input-file: [profile.yaml]\n")
	resolved, err := resolveProfileCommand(t, "local", "--input", "env=@value")
	if err != nil || !slices.Equal(resolved.inputFiles, []string{"profile.yaml"}) || !slices.Equal(resolved.inputFlags, []string{"env=@value"}) {
		t.Fatalf("direct input: %v %v %v", resolved.inputFiles, resolved.inputFlags, err)
	}
	setupDryRunProject(t, "", "profiles:\n  local:\n    input: \"@other.yaml\"\n    input-file: [profile.yaml]\n")
	for _, args := range [][]string{nil, {"--input-file", "cli.yaml"}} {
		if resolved, err := resolveProfileCommand(t, "local", args...); err == nil || !strings.Contains(err.Error(), "use input-file") {
			t.Fatalf("profile @file with %v: files=%v err=%v", args, resolved.inputFiles, err)
		}
	}
	cmd, options := newRunCommandWithOptions()
	const object = `demo::review.scope={"kind":"last_n","count":5}`
	if err := cmd.ParseFlags([]string{"-i", "@a.yaml", "--input-file", "b.json", "--input", "@c.yaml", "-i", object, "@agent task"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(options.inputFiles, []string{"a.yaml", "b.json", "c.yaml"}) || !slices.Equal(options.inputs, []string{object}) || !slices.Equal(cmd.Flags().Args(), []string{"@agent task"}) {
		t.Fatalf("files=%v inputs=%v args=%v", options.inputFiles, options.inputs, cmd.Flags().Args())
	}
}

func TestRunInputFileReferenceErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("invalid.yaml", []byte("[broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	for arg, want := range map[string]string{"@": "file path", "@missing": "read --input-file", "@invalid.yaml": "decode --input-file"} {
		cmd, options := newRunCommandWithOptions()
		err := cmd.ParseFlags([]string{"-i", arg})
		if err == nil {
			_, err = readRunInputAssignments(options.inputs, options.inputFiles, nil)
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %s", arg, err, want)
		}
	}
}
