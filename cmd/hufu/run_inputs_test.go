package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/team"
)

func TestReadRunInputAssignmentsParsesQualifiedCLIAndFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inputs.yaml")
	if err := os.WriteFile(path, []byte("demo::enabled: true\nreview.count: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assignments, err := readRunInputAssignments([]string{`demo::review.scope={"kind":"last_n","count":10}`}, []string{path})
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
			opts.inputFiles = []string{path}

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
