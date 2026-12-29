package evalharness

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/operator"
)

type comparisonManifest struct {
	Evaluation     *modelThresholds `json:"model_evaluation,omitempty"`
	SchemaVersion  int              `json:"schema_version"`
	AllowedFactors []string         `json:"allowed_factors"`
	Cases          []comparisonCase `json:"cases"`
}

type comparisonCase struct {
	CaseID string `json:"case_id"`
	Conditions
	Repetitions []repetition `json:"repetitions"`
}

type Conditions struct {
	InputHash       string `json:"input_hash"`
	AcceptanceHash  string `json:"acceptance_hash"`
	SourceSHA       string `json:"source_sha"`
	EnvironmentHash string `json:"environment_hash"`
	MaxRunMicros    int64  `json:"max_run_micros"`
}

type repetition struct {
	Ordinal int                             `json:"ordinal"`
	Runs    []inspect.EconomicsRunSelection `json:"runs"`
}

type ComparisonReport struct {
	Evaluation *modelEvaluation               `json:"model_evaluation,omitempty"`
	Comparable bool                           `json:"comparable"`
	Groups     []inspect.StrictEconomicsGroup `json:"groups"`
	Pairs      []comparisonPair               `json:"pairs"`
}

type comparisonPair struct {
	CaseID     string             `json:"case_id"`
	Ordinal    int                `json:"ordinal"`
	Comparable bool               `json:"comparable"`
	Reasons    []string           `json:"reasons"`
	Samples    []comparisonSample `json:"samples"`
}

type comparisonSample struct {
	target     string
	latencyMS  *int64
	Selection  inspect.EconomicsRunSelection `json:"selection"`
	Outcome    string                        `json:"outcome"`
	Acceptance string                        `json:"acceptance_state"`
	Model      string                        `json:"model"`
	Observed   *Conditions                   `json:"observed,omitempty"`
}

// CompareRuns evaluates every declared slot, including empty and failed ones.
// Only malformed manifests and cancellation abort the whole report.
func CompareRuns(ctx context.Context, path string) (ComparisonReport, error) {
	var m comparisonManifest
	file, err := os.Open(path)
	if err != nil {
		return ComparisonReport{}, fmt.Errorf("opening comparison manifest: %w", err)
	}
	defer func() { _ = file.Close() }()
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return ComparisonReport{}, fmt.Errorf("reading comparison manifest: %w", err)
	}
	if len(raw) > limit {
		return ComparisonReport{}, fmt.Errorf("comparison manifest exceeds 1 MiB")
	}
	if err := json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)); err != nil {
		return ComparisonReport{}, fmt.Errorf("decoding comparison manifest: %w", err)
	}
	counts, err := m.validate()
	if err != nil {
		return ComparisonReport{}, fmt.Errorf("validating comparison manifest: %w", err)
	}
	report := ComparisonReport{Comparable: true}
	var runs []inspect.EconomicsComparedRun
	seen := map[inspect.EconomicsRunSelection]bool{}
	for _, c := range m.Cases {
		for _, r := range c.Repetitions {
			pair := comparisonPair{CaseID: c.CaseID, Ordinal: r.Ordinal}
			groups := map[string]int{}
			models := map[string]bool{}
			slices.SortFunc(r.Runs, func(a, b inspect.EconomicsRunSelection) int {
				return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.RunID, b.RunID), cmp.Compare(a.BranchID, b.BranchID), cmp.Compare(a.Workspace, b.Workspace))
			})
			for _, sel := range r.Runs {
				if err := ctx.Err(); err != nil {
					return ComparisonReport{}, err
				}
				groups[sel.Group]++
				if counts[sel.RunID] > 1 {
					pair.Reasons = append(pair.Reasons, "duplicate_run")
				}
				sample, run, reasons := observeSample(ctx, filepath.Dir(path), sel, c.Conditions)
				// Preserve every slot for diagnosis, but charge a repeated selection once.
				if !seen[run.Selection] {
					seen[run.Selection] = true
					runs = append(runs, run)
				}
				pair.Samples = append(pair.Samples, sample)
				pair.Reasons = append(pair.Reasons, reasons...)
				if sample.Model != "" {
					models[sample.Model] = true
				}
			}
			for _, group := range []string{"baseline", "candidate"} {
				if groups[group] == 0 {
					pair.Reasons = append(pair.Reasons, "missing_pair")
				}
				if groups[group] > 1 {
					pair.Reasons = append(pair.Reasons, "duplicate_group")
				}
			}
			if len(models) > 1 && len(m.AllowedFactors) == 0 {
				pair.Reasons = append(pair.Reasons, "model_mismatch")
			}
			slices.Sort(pair.Reasons)
			pair.Reasons = slices.Compact(pair.Reasons)
			pair.Comparable = len(pair.Reasons) == 0
			report.Comparable = report.Comparable && pair.Comparable
			report.Pairs = append(report.Pairs, pair)
		}
	}
	slices.SortFunc(report.Pairs, func(a, b comparisonPair) int {
		return cmp.Or(cmp.Compare(a.CaseID, b.CaseID), cmp.Compare(a.Ordinal, b.Ordinal))
	})
	report.Groups, err = inspect.StrictEconomicsGroups(runs)
	if err != nil {
		return ComparisonReport{}, fmt.Errorf("aggregating comparison economics: %w", err)
	}
	if m.Evaluation != nil {
		report.Evaluation = evaluateModels(report, *m.Evaluation)
	}
	return report, ctx.Err()
}

func (m comparisonManifest) validate() (map[string]int, error) {
	if m.SchemaVersion != 1 || len(m.Cases) == 0 || m.AllowedFactors == nil || len(m.AllowedFactors) > 1 || len(m.AllowedFactors) == 1 && m.AllowedFactors[0] != "model" {
		return nil, fmt.Errorf("expected comparison version 1, cases and allowed_factors of [] or [\"model\"]")
	}
	if p := m.Evaluation; p != nil && (len(m.AllowedFactors) != 1 || p.MinSamples < 1 || p.MinPassRate <= 0 || p.MinPassRate > 1 || p.MaxP95MS <= 0 || p.BudgetMicros <= 0 || p.MinSavingsMicros <= 0) {
		return nil, fmt.Errorf("model evaluation requires model as the allowed factor, positive thresholds and min_pass_rate in (0,1]")
	}
	counts := map[string]int{}
	seen := map[string]bool{}
	total := 0
	for _, c := range m.Cases {
		if strings.TrimSpace(c.CaseID) == "" || strings.TrimSpace(c.CaseID) != c.CaseID || seen[c.CaseID] || len(c.Repetitions) == 0 {
			return nil, fmt.Errorf("expected unique case IDs with repetitions")
		}
		seen[c.CaseID] = true
		ordinals := map[int]bool{}
		for _, r := range c.Repetitions {
			if r.Ordinal <= 0 || ordinals[r.Ordinal] {
				return nil, fmt.Errorf("expected unique positive repetition ordinals per case")
			}
			ordinals[r.Ordinal] = true
			for _, s := range r.Runs {
				total++
				if total > 100 || (s.Group != "baseline" && s.Group != "candidate") {
					return nil, fmt.Errorf("expected at most 100 baseline or candidate runs")
				}
				counts[s.RunID]++
			}
		}
	}
	return counts, nil
}

func observeSample(ctx context.Context, dir string, s inspect.EconomicsRunSelection, want Conditions) (comparisonSample, inspect.EconomicsComparedRun, []string) {
	sample := comparisonSample{Selection: s}
	for _, value := range []string{s.Workspace, s.BranchID, s.RunID} {
		if value == "" || strings.TrimSpace(value) != value {
			return sample, inspect.EconomicsComparedRun{Selection: s, CostReasons: []string{"missing_evidence"}}, []string{"missing_evidence"}
		}
	}
	if !filepath.IsAbs(s.Workspace) {
		s.Workspace = filepath.Join(dir, s.Workspace)
	}
	// Path aliases name the same selection. ReadEconomicsRun reports bad paths.
	if resolved, err := operator.ResolveWorkspacePath(operator.WorkspaceRequest{RequestedPath: s.Workspace, Mode: "exact"}); err == nil {
		s.Workspace = resolved.WorkspaceExact
	}
	run, events, err := inspect.ReadEconomicsRun(ctx, s)
	if err != nil {
		return sample, inspect.EconomicsComparedRun{Selection: s, CostReasons: []string{"unreadable_run"}}, []string{"unreadable_run"}
	}
	sample.Outcome = run.Economics.RunOutcome
	sample.Acceptance = run.Economics.Acceptance
	got, model, ok := runConditions(run, events)
	if !ok {
		run.CostReasons = append(run.CostReasons, "missing_evidence")
		return sample, run, []string{"missing_evidence"}
	}
	sample.Observed = &got
	sample.Model = model.Model
	sample.target = model.String()
	sample.latencyMS = runLatencyMS(events)
	var reasons []string
	if got.InputHash != want.InputHash {
		reasons = append(reasons, "input_mismatch")
	}
	if got.AcceptanceHash != want.AcceptanceHash {
		reasons = append(reasons, "acceptance_mismatch")
	}
	if got.EnvironmentHash != want.EnvironmentHash {
		reasons = append(reasons, "environment_mismatch")
	}
	if got.SourceSHA != want.SourceSHA {
		reasons = append(reasons, "source_mismatch")
	}
	if got.MaxRunMicros != want.MaxRunMicros {
		reasons = append(reasons, "budget_mismatch")
	}
	return sample, run, reasons
}
