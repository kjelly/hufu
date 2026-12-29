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
	return comparisonRun(t, id, model, statement, goVersion, 0, false)
}

func comparisonRun(t *testing.T, id, model, statement, goVersion string, amount int64, passed bool) inspect.EconomicsRunSelection {
	t.Helper()
	result := team.RunResult{Outcome: team.RunOutcomeFailed, Acceptance: &team.AcceptanceResult{State: team.AcceptanceFailed}}
	if passed {
		result.Outcome = team.RunOutcomeCompleted
		result.Acceptance.State = team.AcceptancePassed
	}
	return comparisonRunResult(t, id, model, statement, goVersion, amount, result)
}

func comparisonRunResult(t *testing.T, id, model, statement, goVersion string, amount int64, result team.RunResult) inspect.EconomicsRunSelection {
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
		stamp := "2026-09-24T00:00:00Z"
		if kind == team.EventRunFinished {
			stamp = "2026-09-24T00:00:01Z"
		}
		if _, err := store.AppendPersisted(team.RunEvent{Timestamp: stamp, Actor: "coordinator", Type: string(kind), Payload: encode(v)}); err != nil {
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
		// As in real runs, ModelID and settings keep the operator's spelling.
		selector, err := execution.ParseExecutionSelector(model)
		if err != nil {
			t.Fatal(err)
		}
		bound := execution.ExecutionTarget{Backend: cmp.Or(selector.Backend, "ollama"), Model: selector.Model}
		target := bound.String()
		var prices []cost.PriceSnapshot
		if amount > 0 {
			catalog, err := cost.NewCatalog(map[string]cost.PriceConfig{target: {BillingMode: cost.BillingMetered, InputUSDPerMillion: "1", OutputUSDPerMillion: "1"}})
			if err != nil {
				t.Fatal(err)
			}
			price, _ := catalog.Resolve(target)
			prices = append(prices, price)
		}
		budget, err := cost.NewPolicySnapshot(cost.RunPolicy{Configured: true, UnknownPricePolicy: cost.UnknownPriceDeny, MaxRunMicros: new(int64(500))}, prices)
		if err != nil {
			t.Fatal(err)
		}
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
		if amount > 0 {
			price := prices[0]
			identity := cost.InvocationIdentity{ProviderInvocationID: "inv-" + id, RunID: id, Agent: "coordinator", Role: "coordinator", Purpose: cost.PurposeCoordinator}
			add(team.EventCostPriceSnapshotResolved, cost.PriceSnapshotResolvedEvent{SchemaVersion: 1, RunID: id, Price: price})
			add(team.EventCostReservationCommitted, cost.ReservationEvent{SchemaVersion: 1, InvocationIdentity: identity, ExecutionTarget: target, PriceSnapshotID: price.ID, BillingMode: cost.BillingMetered, EstimateSource: cost.EstimateAdmissionBound, ReservedMicros: &amount, EstimatedInputTokens: amount, ReservedAt: "2026-09-24T00:00:00Z"})
			settlement := cost.SettlementEvent{SchemaVersion: 1, InvocationIdentity: identity, ExecutionTarget: target, PriceSnapshotID: price.ID, BillingMode: cost.BillingMetered, EstimateSource: cost.EstimateUsage, FinalMicros: &amount, Usage: &cost.TokenUsage{InputTokens: amount}, Outcome: cost.OutcomeSuccess, SettledAt: "2026-09-24T00:00:01Z"}
			add(team.EventCostSettled, settlement)
			add(team.EventCostSettled, settlement)
		}
	}
	add(team.EventRunFinished, result)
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
			if tc.name == "unreadable" || tc.name == "labels" {
				g := got.Groups[1]
				if g.AcceptedRate != nil || g.TotalCostMicros != nil || !slices.Contains(g.CostPerAcceptedRunReasons, tc.reason) {
					t.Fatalf("missing evidence treated as zero: %+v", g)
				}
			}
			if tc.name == "model only" {
				g := got.Groups[0]
				if g.AcceptedRate == nil || *g.AcceptedRate != 0 || g.AcceptanceCounts["failed"] != 1 || !slices.Contains(g.CostPerAcceptedRunReasons, "no_accepted_runs") || !slices.Contains(g.CostPerVerifiedTaskReasons, "unknown_cost") {
					t.Fatalf("lost unpriced failure: %+v", g)
				}
				raw, err := json.Marshal(got)
				if err != nil || !strings.Contains(string(raw), `"cost_per_accepted_run_micros":null`) {
					t.Fatalf("missing unpriced run diagnostics: %s (%v)", raw, err)
				}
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
			reference, _, _ := observeSample(t.Context(), "", a, Conditions{})
			if reference.Observed == nil {
				t.Fatal("baseline has no observed conditions")
			}
			sample, _, reasons := observeSample(t.Context(), "", b, *reference.Observed)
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

func TestCompareRunsSettledCosts(t *testing.T) {
	raw, err := os.ReadFile("testdata/compare/economics.json")
	if err != nil {
		t.Fatal(err)
	}
	var m comparisonManifest
	if err := json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	for i, r := range m.Cases[0].Repetitions {
		for j, s := range r.Runs {
			fixture := comparisonRun(t, s.RunID, []string{"first", "second"}[j], "check", "go1", []int64{30, 70}[i], i == 0 && j == 1)
			r.Runs[j].Workspace = fixture.Workspace
		}
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	raw, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := CompareRuns(t.Context(), path)
	if err != nil || !got.Comparable || len(got.Groups) != 2 {
		t.Fatalf("comparison: %+v %v", got, err)
	}
	b, g := got.Groups[0], got.Groups[1]
	if b.AcceptedRunCount != 0 || b.CostPerAcceptedRunMicros != nil || !slices.Contains(b.CostPerAcceptedRunReasons, "no_accepted_runs") || b.TotalCostMicros == nil || *b.TotalCostMicros != 100 {
		t.Fatalf("zero accepted: %+v", b)
	}
	if g.RunCount != 2 || g.AcceptedRunCount != 1 || g.AcceptedRate == nil || *g.AcceptedRate != 0.5 || g.OutcomeCounts["failed"] != 1 || g.CostPerAcceptedRunMicros == nil || *g.CostPerAcceptedRunMicros != 100 || g.RecordedInvocations != 2 || g.UsageInvocations != 2 || g.KnownCostCoverage == nil || *g.KnownCostCoverage != 1 || g.CostPerVerifiedTaskMicros != nil || !slices.Contains(g.CostPerVerifiedTaskReasons, "no_samples") {
		t.Fatalf("wrong economics: %+v", g)
	}
}

func TestCompareRunsChargesRepeatedSelectionOnce(t *testing.T) {
	run := comparisonRun(t, "a", "first", "check", "go1", 30, true)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(run.Workspace, link); err != nil {
		t.Fatal(err)
	}
	other := comparisonRun(t, "b", "first", "check", "go1", 30, true)
	for _, tc := range []struct {
		name, workspace, runID string
		runs                   int
		total                  *int64
		coverage               *float64
	}{
		{"same spelling", run.Workspace, "a", 1, new(int64(30)), new(1.0)},
		{"trailing slash", run.Workspace + "/", "a", 1, new(int64(30)), new(1.0)},
		{"symlink", link, "a", 1, new(int64(30)), new(1.0)},
		{"distinct run", other.Workspace, "b", 2, new(int64(60)), new(1.0)},
		{"unreadable run", run.Workspace, "absent", 2, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := run
			second.Workspace, second.RunID = tc.workspace, tc.runID
			m := comparisonManifest{SchemaVersion: 1, AllowedFactors: []string{}, Cases: []comparisonCase{{CaseID: "case", Repetitions: []repetition{
				{Ordinal: 1, Runs: []inspect.EconomicsRunSelection{run}}, {Ordinal: 2, Runs: []inspect.EconomicsRunSelection{second}},
			}}}}
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := CompareRuns(t.Context(), path)
			if err != nil || len(got.Groups) != 1 || len(got.Pairs) != 2 {
				t.Fatalf("comparison: %+v %v", got, err)
			}
			g := got.Groups[0]
			if g.RunCount != tc.runs || !reflect.DeepEqual(g.TotalCostMicros, tc.total) || !reflect.DeepEqual(g.KnownCostCoverage, tc.coverage) {
				t.Fatalf("wrong charge: %+v", g)
			}
		})
	}
}

func TestCompareRunsModelEvaluation(t *testing.T) {
	raw, err := os.ReadFile("testdata/compare/economics.json")
	if err != nil {
		t.Fatal(err)
	}
	var m comparisonManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, r := range m.Cases[0].Repetitions {
		for j, s := range r.Runs {
			r.Runs[j].Workspace = comparisonRun(t, s.RunID, []string{"first", "second"}[j], "check", "go1", []int64{70, 30}[j], true).Workspace
		}
	}
	for _, tc := range []struct {
		name, reason             string
		minimum, latency, budget int
	}{
		{"eligible", "all_conditions_met", 2, 1000, 200},
		{"too few", "insufficient_samples", 3, 1000, 200},
		{"slow", "latency_exceeded", 2, 999, 200},
		{"over budget", "budget_exceeded", 2, 1000, 199},
		{"cheaper but worse", "quality_regression", 2, 1000, 200},
		{"below floor", "quality_below_floor", 2, 1000, 200},
		{"missing outcome", "missing_outcome", 2, 1000, 200},
		{"missing price", "incomplete_cost", 2, 1000, 200},
		{"missing pair", "incomparable_pairs", 2, 1000, 200},
		{"mixed models", "mixed_models", 2, 1000, 200},
		{"no savings", "insufficient_savings", 2, 1000, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot := &m.Cases[0].Repetitions[1].Runs[1]
			old := *slot
			defer func() { *slot = old }()
			floor := 0.5
			switch tc.name {
			case "below floor", "cheaper but worse":
				slot.Workspace = comparisonRun(t, "d", "second", "check", "go1", 30, false).Workspace
				if tc.name == "below floor" {
					floor = 1
				}
			case "missing outcome":
				b := &m.Cases[0].Repetitions[1].Runs[0]
				saved := *b
				defer func() { *b = saved }()
				b.Workspace = comparisonRunResult(t, "c", "first", "check", "go1", 70, team.RunResult{RunID: "other", Outcome: team.RunOutcomeFailed}).Workspace
			case "missing price":
				slot.Workspace = comparisonRun(t, "d", "second", "check", "go1", 0, true).Workspace
			case "missing pair":
				slot.Workspace = ""
			case "no savings":
				slot.Workspace = comparisonRun(t, "d", "second", "check", "go1", 110, true).Workspace
			case "mixed models":
				slot.Workspace = comparisonRun(t, "d", "third", "check", "go1", 30, true).Workspace
			}
			m.Evaluation = &modelThresholds{MinSamples: tc.minimum, MinPassRate: floor, MaxP95MS: int64(tc.latency), BudgetMicros: int64(tc.budget), MinSavingsMicros: 1}
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := CompareRuns(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			e := got.Evaluation
			if e == nil {
				t.Fatal("missing evaluation")
			}
			if tc.name == "cheaper but worse" && (e.Models[1].Failures["failed"] != 1 || *e.Models[1].CostPerAcceptedRunMicros != 60) {
				t.Fatalf("lost failed run: %+v", e.Models[1])
			}
			if tc.name == "eligible" {
				c := e.Models[1]
				if c.Target != "ollama/second" || c.VersionAvailable || c.Cases["verify-output"] != 2 || *c.P95MS != 1000 || *c.CostPerAcceptedRunMicros != 30 || *c.PassRate != 1 {
					t.Fatalf("candidate %+v", c)
				}
			}
			if e.Recommend != (tc.name == "eligible") || !slices.Contains(e.Reasons, tc.reason) {
				t.Fatalf("decision %+v, groups %+v", e, got.Groups)
			}
			replay, err := CompareRuns(t.Context(), path)
			if err != nil || !reflect.DeepEqual(got, replay) {
				t.Fatalf("replay changed: %v", err)
			}
		})
	}
}

func TestModelLatency(t *testing.T) {
	events := []team.RunEvent{{Type: string(team.EventRunStarted), Timestamp: "2026-09-24T00:00:00Z"}, {Type: string(team.EventRunFinished), Timestamp: "2026-09-24T00:00:00.001001Z"}}
	if ms := runLatencyMS(events); ms == nil || *ms != 2 {
		t.Fatalf("rounded latency %v", ms)
	}
	if runLatencyMS(events[:1]) != nil {
		t.Fatal("missing finish counted as latency")
	}
	var pairs []comparisonPair
	for i := 20; i > 0; i-- {
		pairs = append(pairs, comparisonPair{Samples: []comparisonSample{{latencyMS: new(int64(i))}}})
	}
	metrics, _ := summarizeModel(inspect.StrictEconomicsGroup{}, pairs)
	if *metrics.P95MS != 19 {
		t.Fatalf("P95 = %d", *metrics.P95MS)
	}
	pairs[0].Samples[0].latencyMS = nil
	metrics, reasons := summarizeModel(inspect.StrictEconomicsGroup{}, pairs)
	if metrics.P95MS != nil || !slices.Contains(reasons, "missing_latency") {
		t.Fatal("incomplete latency accepted")
	}
}
