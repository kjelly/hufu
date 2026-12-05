package team

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const reviewModelsInput = "pr.review-models"

func reviewModelAssignment(value string) RunInputAssignment {
	return RunInputAssignment{Name: reviewModelsInput, RawValue: []byte(value), Source: RunInputSourceCLI, Location: "--input[1]"}
}

func TestRunInputModelSelections(t *testing.T) {
	definitions := []RunInputDefinition{
		{Name: reviewModelsInput, ModelRoutes: true, Default: json.RawMessage(`[]`), Schema: RunInputSchema{Type: "array", Items: &RunInputSchema{Type: "string"}}},
		{Name: "pr.note", Schema: RunInputSchema{Type: "string"}},
	}
	for _, tc := range []struct {
		name        string
		assignments []RunInputAssignment
		want        []ExecutionInputModelRouteSnapshot
		wantErr     string
	}{
		{name: "absent input keeps default routing"},
		{name: "empty list keeps default routing", assignments: []RunInputAssignment{reviewModelAssignment(`[]`)}},
		{
			name:        "canonical targets keep operator order",
			assignments: []RunInputAssignment{reviewModelAssignment(`["ollama/glm-5.3-flash:cloud","local/deepseek-v4.1-flash:cloud"]`)},
			want:        []ExecutionInputModelRouteSnapshot{{Input: reviewModelsInput, Models: []string{"ollama/glm-5.3-flash:cloud", "ollama/deepseek-v4.1-flash:cloud"}}},
		},
		{
			name:        "file source is explicit",
			assignments: []RunInputAssignment{{Name: reviewModelsInput, RawValue: []byte(`["ollama/a","ollama/b"]`), Source: RunInputSourceFile}},
			want:        []ExecutionInputModelRouteSnapshot{{Input: reviewModelsInput, Models: []string{"ollama/a", "ollama/b"}}},
		},
		{
			name:        "resolver source cannot add models",
			assignments: []RunInputAssignment{{Name: reviewModelsInput, RawValue: []byte(`["ollama/a","ollama/b"]`), Source: RunInputSourceResolver}},
		},
		{
			name:        "other inputs are ignored",
			assignments: []RunInputAssignment{{Name: "pr.note", RawValue: []byte(`"ollama/a"`), Source: RunInputSourceCLI}},
		},
		{name: "duplicate after normalization", assignments: []RunInputAssignment{reviewModelAssignment(`["local/a","OLLAMA/a"]`)}, wantErr: `input_invalid: pr.review-models: model "OLLAMA/a" duplicates "ollama/a"`},
		{name: "bare model", assignments: []RunInputAssignment{reviewModelAssignment(`["ollama/a","glm"]`)}, wantErr: `input_invalid: pr.review-models: model "glm": requires a backend-qualified`},
		{name: "whitespace", assignments: []RunInputAssignment{reviewModelAssignment(`["ollama/a b","ollama/c"]`)}, wantErr: `input_invalid: pr.review-models: model "ollama/a b"`},
		{name: "invalid backend", assignments: []RunInputAssignment{reviewModelAssignment(`["bad backend!/a","ollama/c"]`)}, wantErr: `input_invalid: pr.review-models: model "bad backend!/a"`},
		{name: "schema violation", assignments: []RunInputAssignment{reviewModelAssignment(`"ollama/a"`)}, wantErr: "input_invalid: pr.review-models"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runInputModelSelections(definitions, tc.assignments, "hufu-pr")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("selections = %#v, want %#v", got, tc.want)
			}
			for index := range got {
				if got[index].Input != tc.want[index].Input || !slices.Equal(got[index].Models, tc.want[index].Models) {
					t.Fatalf("selections = %#v, want %#v", got, tc.want)
				}
			}
		})
	}
}

func TestModelRouteInputDeclaration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		yaml    runInputDefinitionYAML
		wantErr string
	}{
		{name: "string list", yaml: runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "array", Items: &runInputSchemaYAML{Type: "string"}}, Default: []any{}, ModelRoutes: true}},
		{name: "single string", yaml: runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "string"}, ModelRoutes: true}},
		{name: "integer", yaml: runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "integer"}, ModelRoutes: true}, wantErr: "requires a string or an array of strings"},
		{name: "object items", yaml: runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "array", Items: &runInputSchemaYAML{Type: "object"}}, ModelRoutes: true}, wantErr: "requires a string or an array of strings"},
		{name: "non-empty default", yaml: runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "array", Items: &runInputSchemaYAML{Type: "string"}}, Default: []any{"ollama/a"}, ModelRoutes: true}, wantErr: "cannot declare a non-empty default"},
		{
			name: "resolver", wantErr: "accepts only explicit operator values; remove the resolver",
			yaml: runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "string"}, ModelRoutes: true, Resolver: &runInputResolverYAML{RunInputResolverSpec: RunInputResolverSpec{
				ID: "models", Capability: "read-models", Type: "resolve_models", Source: "invocation_prompt", SideEffect: "none", Timeout: 5,
			}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			definitions, err := normalizeRunInputDefinitions(map[string]runInputDefinitionYAML{"review.models": tc.yaml})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), "inputs.review.models.model-routes: "+tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !definitions[0].ModelRoutes {
				t.Fatal("model-routes declaration was not retained")
			}
		})
	}
}

func loadHufuPRPolicySession(t *testing.T, workspace string) *TeamSession {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	session, err := LoadTeam(filepath.Join(filepath.Dir(source), "..", "..", ".agent-teams", "hufu-pr"), nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	session.Workspace = workspace
	if err := session.SetCompatibilityWorkspaceScope(workspace); err != nil {
		t.Fatal(err)
	}
	session.Config.WorkerModel = "ollama/primary"
	session.Config.CoordinatorModel = "ollama/primary"
	return session
}

func newHufuPRPolicyCoordinator(t *testing.T, workspace string, assignments ...RunInputAssignment) (*Coordinator, error) {
	t.Helper()
	c, err := NewCoordinator(loadHufuPRPolicySession(t, workspace), "http://127.0.0.1:9/v1", "", nil, nil, RoleModels{}, 2, false, false, false, nil, nil, nil, false, "", true, false, nil, false, false, WithRunInputModelAssignments(assignments))
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, nil
}

func TestHufuPRReviewModelsEnterExecutionPolicy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	for _, tc := range []struct {
		name       string
		assignment *RunInputAssignment
		wantModels []string
		wantErr    string
	}{
		{name: "no selection keeps single-model policy"},
		{
			name:       "explicit models are admitted",
			assignment: new(reviewModelAssignment(`["ollama/deepseek-v4.1-flash:cloud","ollama/glm-5.3-flash:cloud"]`)),
			wantModels: []string{"ollama/deepseek-v4.1-flash:cloud", "ollama/glm-5.3-flash:cloud"},
		},
		{name: "unconfigured backend", assignment: new(reviewModelAssignment(`["ollama/a","nowhere/b"]`)), wantErr: `input_invalid: pr.review-models: model "nowhere/b"`},
		{name: "agent backend", assignment: new(reviewModelAssignment(`["ollama/a","codex/gpt-5"]`)), wantErr: `input_invalid: pr.review-models: model "codex/gpt-5" must use a configured direct language-model backend`},
		{name: "duplicate", assignment: new(reviewModelAssignment(`["ollama/a","local/a"]`)), wantErr: `input_invalid: pr.review-models: model "local/a" duplicates "ollama/a"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var assignments []RunInputAssignment
			if tc.assignment != nil {
				assignments = append(assignments, *tc.assignment)
			}
			c, err := newHufuPRPolicyCoordinator(t, t.TempDir(), assignments...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("coordinator error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			snapshot := c.ExecutionPolicySnapshot()
			if err := validateExecutionPolicySnapshot(snapshot); err != nil {
				t.Fatal(err)
			}
			if len(tc.wantModels) == 0 {
				if len(snapshot.InputModelRoutes) != 0 {
					t.Fatalf("input model routes = %#v, want none", snapshot.InputModelRoutes)
				}
				return
			}
			if len(snapshot.InputModelRoutes) != 1 || snapshot.InputModelRoutes[0].Input != reviewModelsInput || !slices.Equal(snapshot.InputModelRoutes[0].Models, tc.wantModels) {
				t.Fatalf("input model routes = %#v, want %v", snapshot.InputModelRoutes, tc.wantModels)
			}
			for _, model := range tc.wantModels {
				route := snapshotRoute(t, snapshot, model)
				if route.Backend != "ollama" || route.ProviderKey == "" {
					t.Fatalf("route %q = %#v, want a frozen ollama provider route", model, route)
				}
			}
		})
	}
}

func TestHufuPRResumeKeepsFrozenReviewModelRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	workspace := t.TempDir()
	selected := reviewModelAssignment(`["ollama/primary-review","ollama/secondary-review"]`)
	admit := func(c *Coordinator) error {
		c.SetSessionData(LoadSession(workspace))
		err := c.FreezeExecutionPolicyAtStartup()
		return err
	}

	first, err := newHufuPRPolicyCoordinator(t, workspace, selected)
	if err != nil {
		t.Fatal(err)
	}
	first.SetSessionData(NewSession())
	if err := first.FreezeExecutionPolicyAtStartup(); err != nil {
		t.Fatalf("first admission: %v", err)
	}
	frozen := first.ExecutionPolicySnapshot()

	resumed, err := newHufuPRPolicyCoordinator(t, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := admit(resumed); err != nil {
		t.Fatalf("resume without the input: %v", err)
	}
	if got := resumed.ExecutionPolicySnapshot(); got.ConfigurationHash != frozen.ConfigurationHash || !slices.Equal(got.InputModelRoutes[0].Models, frozen.InputModelRoutes[0].Models) {
		t.Fatalf("resumed policy = %#v, want the frozen routes %#v", got.InputModelRoutes, frozen.InputModelRoutes)
	}

	repeated, err := newHufuPRPolicyCoordinator(t, workspace, selected)
	if err != nil {
		t.Fatal(err)
	}
	if err := admit(repeated); err != nil {
		t.Fatalf("resume with the same input: %v", err)
	}

	changed, err := newHufuPRPolicyCoordinator(t, workspace, reviewModelAssignment(`["ollama/primary-review","ollama/other-review"]`))
	if err != nil {
		t.Fatal(err)
	}
	if err := admit(changed); err == nil || !strings.Contains(err.Error(), "input_model_routes") {
		t.Fatalf("resume with a different selection error = %v, want policy drift on input_model_routes", err)
	}
}

func TestRunInputModelRoutesRejectUnadmittedValuesBeforeEvidence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	admitted, err := newHufuPRPolicyCoordinator(t, t.TempDir(), reviewModelAssignment(`["ollama/a","ollama/b"]`))
	if err != nil {
		t.Fatal(err)
	}
	unadmitted, err := newHufuPRPolicyCoordinator(t, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		c       *Coordinator
		value   string
		wantErr string
	}{
		{name: "admitted selection", c: admitted, value: `["ollama/a","ollama/b"]`},
		{name: "same selection after normalization", c: admitted, value: `["local/a","ollama/b"]`},
		{name: "empty value selects no models", c: admitted, value: `[]`},
		{name: "model outside the frozen policy", c: admitted, value: `["ollama/a","ollama/c"]`, wantErr: `input_invalid: pr.review-models: model "ollama/c" is not admitted`},
		{name: "model admitted only as the worker model", c: admitted, value: `["ollama/primary"]`, wantErr: `input_invalid: pr.review-models: model "ollama/primary" is not admitted`},
		{name: "worker model without a frozen selection", c: unadmitted, value: `["ollama/primary"]`, wantErr: `input_invalid: pr.review-models: model "ollama/primary" is not admitted`},
		{name: "subset of the frozen selection", c: admitted, value: `["ollama/a"]`, wantErr: `does not match the selection ["ollama/a" "ollama/b"] frozen for this run`},
		{name: "frozen selection in another order", c: admitted, value: `["ollama/b","ollama/a"]`, wantErr: `does not match the selection ["ollama/a" "ollama/b"] frozen for this run`},
		{name: "assignment set after the policy froze", c: unadmitted, value: `["ollama/a","ollama/b"]`, wantErr: `input_invalid: pr.review-models: model "ollama/a" is not admitted`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := &RunInputSnapshot{Inputs: []ResolvedRunInput{{Name: reviewModelsInput, CanonicalValue: json.RawMessage(tc.value)}}}
			err := tc.c.validateRunInputModelRoutes(snapshot)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// Recovery and preview commands reject --input, so their read-only
// coordinators must restore the frozen selections from the snapshot they check.
// An extra-model leaf clone must keep them too.
func TestFrozenReviewModelRoutesMatchRecoveryAndLeafPolicies(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	workspace := t.TempDir()
	first, err := newHufuPRPolicyCoordinator(t, workspace, reviewModelAssignment(`["ollama/primary-review","ollama/secondary-review"]`))
	if err != nil {
		t.Fatal(err)
	}
	first.SetSessionData(NewSession())
	if err := first.FreezeExecutionPolicyAtStartup(); err != nil {
		t.Fatalf("first admission: %v", err)
	}
	frozen := first.ExecutionPolicySnapshot()

	for _, tc := range []struct {
		name      string
		validated *ExecutionPolicySnapshot
		wantMatch bool
	}{
		{name: "recovery checked against the frozen snapshot", validated: frozen, wantMatch: true},
		{name: "recovery without a frozen snapshot has no selections", validated: nil, wantMatch: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview, err := NewDryRunCoordinator(DryRunCoordinatorParams{Session: loadHufuPRPolicySession(t, workspace), DefaultProviderURL: "http://127.0.0.1:9/v1", MaxConcurrent: 2, NoNet: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := preview.prepareRecoveryValidation(tc.validated); err != nil {
				t.Fatalf("prepare recovery validation: %v", err)
			}
			matched, err := preview.executionPolicySnapshotMatchesCurrent(frozen)
			if err != nil {
				t.Fatal(err)
			}
			if matched != tc.wantMatch {
				t.Fatalf("recovery policy matches frozen = %v, want %v\n%v", matched, tc.wantMatch, preview.executionPolicySnapshotDriftError(frozen))
			}
		})
	}

	t.Run("extra-model leaf clone", func(t *testing.T) {
		leaf := cloneCoordinator(first, first.session)
		current, err := newExecutionPolicyState(leaf)
		if err != nil {
			t.Fatal(err)
		}
		if current.snapshot.ConfigurationHash != frozen.ConfigurationHash {
			t.Fatalf("leaf policy drifted from the frozen policy:\n%s", executionPolicyDifferences(frozen, current.snapshot))
		}
	})
}
