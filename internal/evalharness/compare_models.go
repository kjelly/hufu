package evalharness

import (
	"slices"
	"time"

	"github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/team"
)

type modelThresholds struct {
	MinSamples       int     `json:"min_samples"`
	MinPassRate      float64 `json:"min_pass_rate"`
	MaxP95MS         int64   `json:"max_p95_ms"`
	BudgetMicros     int64   `json:"budget_micros"`
	MinSavingsMicros int64   `json:"min_savings_micros"`
}

type modelEvaluation struct {
	Thresholds modelThresholds `json:"thresholds"`
	Models     []modelMetrics  `json:"models"`
	Recommend  bool            `json:"recommend_candidate"`
	Reasons    []string        `json:"reasons"`
}

type modelMetrics struct {
	Group  string `json:"group"`
	Target string `json:"execution_target"`
	// Runtime telemetry binds a target, but does not attest model weights.
	VersionAvailable         bool           `json:"version_available"`
	Cases                    map[string]int `json:"repetitions_by_case"`
	PassRate                 *float64       `json:"pass_rate"`
	P95MS                    *int64         `json:"p95_ms"`
	CostPerAcceptedRunMicros *int64         `json:"cost_per_accepted_run_micros"`
	Failures                 map[string]int `json:"failures"`
}

// Measure wall time including failed attempts and retries. Round up so a
// fractional millisecond over the limit cannot be reported as a pass.
func runLatencyMS(events []team.RunEvent) *int64 {
	var start, finish time.Time
	for _, event := range events {
		switch team.EventType(event.Type) {
		case team.EventRunStarted:
			start, _ = time.Parse(time.RFC3339Nano, event.Timestamp)
		case team.EventRunFinished:
			finish, _ = time.Parse(time.RFC3339Nano, event.Timestamp)
		}
	}
	if start.IsZero() || finish.IsZero() || finish.Before(start) {
		return nil
	}
	elapsed := finish.Sub(start)
	ms := elapsed.Milliseconds()
	if elapsed%time.Millisecond != 0 {
		ms++
	}
	return &ms
}

func summarizeModel(group inspect.StrictEconomicsGroup, pairs []comparisonPair) (modelMetrics, []string) {
	m := modelMetrics{Group: group.Group, Cases: map[string]int{}, PassRate: group.AcceptedRate, CostPerAcceptedRunMicros: group.CostPerAcceptedRunMicros, Failures: map[string]int{}}
	var times []int64
	mixed, missingOutcome := false, false
	for _, pair := range pairs {
		for _, s := range pair.Samples {
			if s.Selection.Group != group.Group {
				continue
			}
			m.Cases[pair.CaseID]++
			if m.Target == "" {
				m.Target = s.target
			}
			if s.target != "" && m.Target != s.target {
				mixed = true
			}
			if s.latencyMS != nil {
				times = append(times, *s.latencyMS)
			}
			switch team.RunOutcome(s.Outcome) {
			case team.RunOutcomeCompleted:
				switch team.AcceptanceState(s.Acceptance) {
				case team.AcceptancePassed:
				case team.AcceptanceFailed:
					m.Failures["acceptance_failed"]++
				default:
					missingOutcome = true
				}
			case team.RunOutcomeUnverified, team.RunOutcomePartial, team.RunOutcomeBlocked,
				team.RunOutcomeFailed, team.RunOutcomeCancelled, team.RunOutcomeStalled:
				m.Failures[s.Outcome]++
			default:
				missingOutcome = true
			}
		}
	}
	var reasons []string
	if mixed {
		m.Target = ""
		reasons = append(reasons, "mixed_models")
	}
	if len(times) != len(pairs) || len(times) == 0 {
		reasons = append(reasons, "missing_latency")
	} else {
		slices.Sort(times)
		// Nearest rank ceil(0.95*n), converted to a zero-based index.
		m.P95MS = new(times[(95*len(times)-1)/100])
	}
	if group.TotalCostMicros == nil || group.KnownCostCoverage == nil || *group.KnownCostCoverage != 1 {
		reasons = append(reasons, "incomplete_cost")
	}
	if group.CostPerAcceptedRunMicros == nil {
		reasons = append(reasons, "missing_unit_cost")
	}
	if group.AcceptedRate == nil || missingOutcome {
		m.PassRate = nil
		m.CostPerAcceptedRunMicros = nil
		reasons = append(reasons, "missing_outcome")
	}
	return m, reasons
}

func evaluateModels(report ComparisonReport, p modelThresholds) *modelEvaluation {
	e := &modelEvaluation{Thresholds: p}
	if !report.Comparable || len(report.Groups) != 2 {
		e.Reasons = []string{"incomparable_pairs"}
		return e
	}
	for _, g := range report.Groups {
		m, reasons := summarizeModel(g, report.Pairs)
		e.Models = append(e.Models, m)
		e.Reasons = append(e.Reasons, reasons...)
	}
	if len(e.Reasons) > 0 {
		return e
	}
	// StrictEconomicsGroups orders the two manifest groups by name.
	b, c := e.Models[0], e.Models[1]
	baseline, candidate := report.Groups[0], report.Groups[1]
	reject := func(condition bool, reason string) {
		if condition {
			e.Reasons = append(e.Reasons, reason)
		}
	}
	reject(b.Target == c.Target, "same_model")
	reject(len(report.Pairs) < p.MinSamples, "insufficient_samples")
	reject(*c.PassRate < p.MinPassRate, "quality_below_floor")
	reject(*c.PassRate < *b.PassRate, "quality_regression")
	reject(*c.P95MS > p.MaxP95MS, "latency_exceeded")
	reject(*baseline.TotalCostMicros > p.BudgetMicros-*candidate.TotalCostMicros, "budget_exceeded")
	reject(*b.CostPerAcceptedRunMicros-*c.CostPerAcceptedRunMicros < p.MinSavingsMicros, "insufficient_savings")
	if len(e.Reasons) == 0 {
		e.Recommend = true
		e.Reasons = []string{"all_conditions_met"}
	}
	return e
}
