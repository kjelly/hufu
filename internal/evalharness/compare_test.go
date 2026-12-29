package evalharness

import (
	"cmp"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/buildinfo"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/modelprofile"
	"github.com/kjelly/hufu/internal/team"
)

func comparisonFixture(t *testing.T, id, model, statement, goVersion string) inspect.EconomicsRunSelection {
	t.Helper()
	dir := t.TempDir()
	store, err := team.NewEventStore(dir, id, "session")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	encode := func(v any) []byte {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	add := func(kind team.EventType, v any) {
		if _, err := store.AppendPersisted(team.RunEvent{Actor: "coordinator", Type: string(kind), Payload: encode(v)}); err != nil {
			t.Fatal(err)
		}
	}
	build := &buildinfo.Info{Revision: strings.Repeat("a", 40), Modified: new(false), GoVersion: goVersion, Source: "build_info"}
	add(team.EventRunStarted, team.LifecycleEventPayload{Team: "experiment", TeamRevision: "rev", HufuBuild: build})
	if model != "" {
		text := team.RunInputSchema{Type: "string"}
		req := team.RunInputSchema{Type: "object", AdditionalProperties: new(false), Properties: map[string]team.RunInputSchema{
			"id": text, "statement": text, "required": {Type: "boolean"}, "source_quote": text, "verification": text,
		}}
		def := team.RunInputDefinition{Name: "hufu.request_acceptance", Schema: team.RunInputSchema{Type: "object", AdditionalProperties: new(false), Properties: map[string]team.RunInputSchema{
			"version": {Type: "integer"}, "request": text, "requirements": {Type: "array", Items: &req},
		}}}
		contract := team.RequestAcceptanceContract{Version: 1, Request: "verify output", Requirements: []team.RequestRequirement{{ID: "requirement-1", Statement: statement, SourceQuote: "output", Required: true, Verification: "response"}}}
		assignment := team.RunInputAssignment{Name: def.Name, RawValue: encode(contract), Source: team.RunInputSourceCLI}
		inputs, err := team.ResolveRunInputSnapshot([]team.RunInputDefinition{def}, []team.RunInputAssignment{assignment}, id, "inv-"+id, "experiment")
		if err != nil {
			t.Fatal(err)
		}
		budget, err := cost.NewPolicySnapshot(cost.RunPolicy{Configured: true, UnknownPricePolicy: cost.UnknownPriceDeny, MaxRunMicros: new(int64(500))}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// As in real runs, ModelID and settings keep the operator's spelling.
		selector, err := execution.ParseExecutionSelector(model)
		if err != nil {
			t.Fatal(err)
		}
		bound := execution.ExecutionTarget{Backend: cmp.Or(selector.Backend, "ollama"), Model: selector.Model}
		target := bound.String()
		routes := []team.ExecutionModelRouteSnapshot{{Model: target, Backend: bound.Backend}, {Model: "ollama/middle", Backend: "ollama"}}
		if model != target {
			routes = append(routes, team.ExecutionModelRouteSnapshot{Model: model, Backend: bound.Backend})
		}
		slices.SortFunc(routes, func(a, b team.ExecutionModelRouteSnapshot) int { return cmp.Compare(a.Model, b.Model) })
		policy := team.ExecutionPolicySnapshot{
			Version: 5, TeamMaxConcurrent: 1, DefaultLLMBackend: "ollama", Cost: budget,
			Backends:    []team.ExecutionBackendPolicySnapshot{{Backend: "ollama", Kind: "llm", IdentityHash: "fixture"}, {Backend: "openai", Kind: "llm", IdentityHash: "fixture"}},
			ModelRoutes: routes, ExecutionWorlds: []team.ExecutionWorldPolicySnapshot{}, RunInputSchemaHash: inputs.SchemaHash,
			Launch: &team.LaunchSettings{Version: 1, CoordinatorModel: target, WorkerModel: model,
				Agents: map[string]team.LaunchAgentSettings{"worker": {Generation: team.LaunchGeneration{Model: target, Temperature: "0.2"}}}},
		}
		policy.ConfigurationHash = fmt.Sprintf("%x", sha256.Sum256(encode(policy)))
		if err := team.ValidateExecutionPolicySnapshot(&policy); err != nil {
			t.Fatal(err)
		}
		add(team.EventExecutionPolicySnapshot, policy)
		add(team.EventRunInputsResolved, inputs)
		add(team.EventModelProfileResolved, modelprofile.TelemetryProjection{SchemaVersion: 1, InvocationID: "inv-" + id, Provider: bound.Backend, ExecutionTarget: target, ModelID: model})
	}
	add(team.EventRunFinished, team.LifecycleEventPayload{Outcome: team.RunOutcomeFailed, AcceptanceState: team.AcceptanceFailed})
	return inspect.EconomicsRunSelection{Group: "candidate", Workspace: dir, BranchID: "main", RunID: id}
}

func TestCompareRuns(t *testing.T) {
	a := comparisonFixture(t, "a", "first", "check", "go1")
	a.Group = "baseline"
	b := comparisonFixture(t, "b", "second", "check", "go1")
	swapped := comparisonFixture(t, "c", "second", "changed", "go1")
	drift := comparisonFixture(t, "d", "second", "check", "go2")
	labels := comparisonFixture(t, "e", "", "", "")
	raw, err := os.ReadFile("testdata/compare/valid.json")
	if err != nil {
		t.Fatal(err)
	}
	var example comparisonManifest
	if err := json.Unmarshal(raw, &example, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	frozen := example.Cases[0].Conditions
	file := filepath.Join(t.TempDir(), "manifest.json")
	compare := func(m comparisonManifest) ComparisonReport {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		report, err := CompareRuns(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	t.Run("reused run across ordinals", func(t *testing.T) {
		m := example
		m.Cases = slices.Clone(m.Cases)
		m.Cases[0].Repetitions = []repetition{{Ordinal: 2, Runs: []inspect.EconomicsRunSelection{a}}, {Ordinal: 1, Runs: []inspect.EconomicsRunSelection{a, b}}}
		report := compare(m)
		slices.Reverse(m.Cases[0].Repetitions)
		if !reflect.DeepEqual(report, compare(m)) || len(report.Pairs) != 2 || report.Pairs[0].Ordinal != 1 {
			t.Fatal("unstable slots")
		}
		for _, pair := range report.Pairs {
			if pair.Comparable || !slices.Contains(pair.Reasons, "duplicate_run") {
				t.Fatalf("lost duplicate: %+v", pair)
			}
		}
	})
	for _, tc := range []struct {
		name, reason string
		other        inspect.EconomicsRunSelection
	}{
		{"model only", "", b}, {"contract replaced", "acceptance_mismatch", swapped}, {"environment drift", "environment_mismatch", drift}, {"labels", "missing_evidence", labels},
		{"input", "input_mismatch", b}, {"source", "source_mismatch", b}, {"budget", "budget_mismatch", b}, {"undeclared", "model_mismatch", b}, {"missing", "missing_pair", b}, {"duplicate", "duplicate_run", b}, {"extra", "duplicate_group", b}, {"unreadable", "unreadable_run", b},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factors := []string{"model"}
			want := frozen
			runs := []inspect.EconomicsRunSelection{a, tc.other}
			switch tc.name {
			case "input":
				want.InputHash = "wrong"
			case "source":
				want.SourceSHA = strings.Repeat("b", 40)
			case "budget":
				want.MaxRunMicros++
			case "undeclared":
				factors = []string{}
			case "missing":
				runs = runs[:1]
			case "duplicate":
				runs[1] = a
				runs[1].Group = "candidate"
			case "extra":
				runs = append(runs, swapped)
			case "unreadable":
				runs[1].RunID = "absent"
			}
			m := comparisonManifest{SchemaVersion: 1, AllowedFactors: factors, Cases: []comparisonCase{{CaseID: "case", Conditions: want, Repetitions: []repetition{{Ordinal: 1, Runs: runs}}}}}
			got := compare(m)
			slices.Reverse(runs)
			if !reflect.DeepEqual(compare(m), got) {
				t.Fatal("order changed result")
			}
			pair := got.Pairs[0]
			if got.Comparable != (tc.reason == "") || pair.Comparable != got.Comparable || len(pair.Samples) != len(runs) || tc.reason != "" && !slices.Contains(pair.Reasons, tc.reason) {
				t.Fatalf("unexpected pair: %+v", pair)
			}
			if pair.Samples[0].Outcome != "failed" {
				t.Fatalf("lost failure: %+v", pair)
			}
		})
	}
}

func TestCompareRunsRejectsMalformedManifest(t *testing.T) {
	const slot = `{"ordinal":1,"runs":[]}`
	manifest := func(version, factors, cases string) string {
		return `{"schema_version":` + version + `,"allowed_factors":` + factors + `,"cases":[` + cases + `]}`
	}
	caseWith := func(repetitions string) string {
		return `{"case_id":"case","repetitions":[` + repetitions + `]}`
	}
	for _, tc := range []struct{ name, stage, raw string }{
		{"unknown member", "decoding", `{"schema_version":1,"unknown":true}`},
		{"version", "validating", manifest("2", "[]", caseWith(slot))},
		{"unsupported factor", "validating", manifest("1", `["budget"]`, caseWith(slot))},
		{"undeclared factors", "validating", manifest("1", "null", caseWith(slot))},
		{"no cases", "validating", manifest("1", "[]", "")},
		{"no repetitions", "validating", manifest("1", "[]", caseWith(""))},
		{"duplicate case", "validating", manifest("1", "[]", caseWith(slot)+","+caseWith(slot))},
		{"duplicate ordinal", "validating", manifest("1", "[]", caseWith(slot+","+slot))},
		{"unknown group", "validating", manifest("1", "[]", caseWith(`{"ordinal":1,"runs":[{"group":"other","workspace":"w","branch_id":"main","run_id":"a"}]}`))},
		{"oversized", "exceeds", strings.Repeat(" ", 1<<20+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(file, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := CompareRuns(t.Context(), file); err == nil || !strings.Contains(err.Error(), tc.stage) {
				t.Fatalf("expected %s error, got %v", tc.stage, err)
			}
		})
	}
	if _, err := CompareRuns(t.Context(), filepath.Join(t.TempDir(), "absent.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lost open cause: %v", err)
	}
}

func TestCompareRunsAcceptsRecordedModelSpellings(t *testing.T) {
	for _, tc := range []struct{ name, baseline, candidate, reason string }{
		{"legacy local alias", "local/first", "ollama/second", ""},
		{"bare and namespaced ollama", "first", "ollama/org/second", ""},
		{"named backend", "openai/first", "openai/second", ""},
		{"same model spelled differently", "first", "local/first", ""},
		{"backend changed", "first", "openai/first", "environment_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := comparisonFixture(t, "a", tc.baseline, "check", "go1")
			a.Group = "baseline"
			b := comparisonFixture(t, "b", tc.candidate, "check", "go1")
			reference, _ := observeSample(t.Context(), "", a, Conditions{})
			if reference.Observed == nil {
				t.Fatal("baseline has no observed conditions")
			}
			sample, reasons := observeSample(t.Context(), "", b, *reference.Observed)
			if sample.Observed == nil || strings.Join(reasons, ",") != tc.reason {
				t.Fatalf("unexpected reasons %v: %+v", reasons, sample)
			}
		})
	}
}

func TestProfileModel(t *testing.T) {
	for _, tc := range []struct{ name, modelID, target, want string }{
		{"bare ollama", "first", "ollama/first", "ollama/first"},
		{"qualified ollama", "ollama/first", "ollama/first", "ollama/first"},
		{"local alias", "local/first", "ollama/first", "ollama/first"},
		{"namespaced ollama", "ollama/org/first", "ollama/org/first", "ollama/org/first"},
		{"namespaced named backend", "openrouter/org/first", "openrouter/org/first", "openrouter/org/first"},
		{"other model", "openai/second", "openai/first", ""},
		{"other backend", "openai/first", "ollama/first", ""},
		{"namespace is not a backend", "org/first", "ollama/org/first", ""},
		{"missing model", "", "ollama/first", ""},
		{"missing target", "first", "", ""},
		{"unqualified target", "first", "first", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(modelprofile.TelemetryProjection{SchemaVersion: 1, InvocationID: "inv", Provider: "fixture", ExecutionTarget: tc.target, ModelID: tc.modelID})
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := profileModel(raw); ok != (tc.want != "") || got.String() != tc.want {
				t.Fatalf("got %q %v, want %q", got, ok, tc.want)
			}
		})
	}
}
