package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// savedReport is the part of `hufu results report --output json` this tool
// reads. Prompts, paths, findings and model text are deliberately not
// decoded, so they cannot reach a record or the published report.
type savedReport struct {
	ReportMarkdown string `json:"report_markdown"`
	Report         struct {
		HufuBuild struct {
			Revision string `json:"revision"`
			Modified bool   `json:"modified"`
		} `json:"hufu_build"`
		RunID       string    `json:"run_id"`
		StartedAt   time.Time `json:"started_at"`
		CompletedAt time.Time `json:"completed_at"`
		Result      struct {
			Outcome    string `json:"outcome"`
			StopReason string `json:"stop_reason"`
			Response   string `json:"response"`
			Acceptance *struct {
				State string `json:"state"`
			} `json:"acceptance"`
			Metrics *struct {
				ProtocolAttempted int            `json:"protocol_repairs_attempted"`
				ProtocolSucceeded int            `json:"protocol_repairs_succeeded"`
				PolicyAttempted   int            `json:"coordinator_policy_repairs_attempted"`
				PolicySucceeded   int            `json:"coordinator_policy_repairs_succeeded"`
				RepairFailures    map[string]int `json:"protocol_repair_failures_by_reason"`
			} `json:"metrics"`
			RunInputs struct {
				Inputs []struct {
					Name  string          `json:"name"`
					Value json.RawMessage `json:"value"`
				} `json:"inputs"`
			} `json:"run_inputs"`
		} `json:"result"`
		Tasks []struct {
			ID         string `json:"ID"`
			PlanTaskID string `json:"plan_task_id"`
			Agent      string `json:"Agent"`
			Status     string `json:"Status"`
			Retries    int    `json:"Retries"`
			Output     string `json:"Output"`
			Target     *struct {
				Backend string `json:"backend"`
				Model   string `json:"model"`
			} `json:"execution_target"`
		} `json:"tasks"`
	} `json:"report"`
}

type savedTrace struct {
	Data struct {
		RunID   string `json:"run_id"`
		Entries []struct {
			Kind       string `json:"kind"`
			Invocation *struct {
				Usage *struct {
					TotalTokens int64 `json:"total_tokens"`
				} `json:"usage"`
			} `json:"provider_invocation"`
		} `json:"entries"`
	} `json:"data"`
}

type savedRoutes struct {
	Data struct {
		Tasks []struct {
			TaskID  string `json:"task_id"`
			Changed bool   `json:"changed_in_run"`
		} `json:"tasks"`
	} `json:"data"`
}

// recordFromReport builds a record from the saved report of one run. The
// trace supplies token usage and the routes say which tasks the run
// executed; either may be nil, which leaves those measurements missing. A
// trace that does not name the report's run is rejected.
func recordFromReport(report, trace, routes []byte) (Record, error) {
	var saved savedReport
	if err := json.Unmarshal(report, &saved); err != nil {
		return Record{}, fmt.Errorf("decoding saved report: %w", err)
	}
	rep := saved.Report
	if rep.RunID == "" {
		return Record{}, fmt.Errorf("saved report names no run")
	}
	rec := Record{
		RunID:      rep.RunID,
		StartedAt:  rep.StartedAt,
		Outcome:    rep.Result.Outcome,
		StopReason: rep.Result.StopReason,
		Version:    Version{HufuRevision: shortSHA(rep.HufuBuild.Revision), HufuModified: rep.HufuBuild.Modified},
	}
	readable := saved.ReportMarkdown != "" && rep.Result.Response != ""
	rec.ReportReadable = &readable
	if rep.Result.Acceptance != nil {
		rec.Acceptance = rep.Result.Acceptance.State
	}
	if !rep.StartedAt.IsZero() && rep.CompletedAt.After(rep.StartedAt) {
		ms := rep.CompletedAt.Sub(rep.StartedAt).Milliseconds()
		rec.DurationMS = &ms
	}
	if m := rep.Result.Metrics; m != nil {
		attempted, succeeded := m.ProtocolAttempted+m.PolicyAttempted, m.ProtocolSucceeded+m.PolicySucceeded
		rec.RepairsAttempted, rec.RepairsSucceeded = &attempted, &succeeded
		// Sorted, so that equal causes always share one label.
		for _, reason := range slices.Sorted(maps.Keys(m.RepairFailures)) {
			rec.BlockedReason = appendReason(rec.BlockedReason, reason)
		}
	}
	for _, in := range rep.Result.RunInputs.Inputs {
		if err := bindInput(&rec, in.Name, in.Value); err != nil {
			return Record{}, err
		}
	}

	changed := map[string]bool{}
	haveRoutes := false
	if routes != nil {
		var r savedRoutes
		if err := json.Unmarshal(routes, &r); err != nil {
			return Record{}, fmt.Errorf("decoding routes: %w", err)
		}
		haveRoutes = true
		for _, t := range r.Data.Tasks {
			changed[t.TaskID] = t.Changed
		}
	}
	retries := 0
	models := map[string]bool{}
	ordinal := map[string]int{}
	blocking := map[string]bool{}
	for _, t := range rep.Tasks {
		stage := t.PlanTaskID
		if stage == "" {
			stage = t.Agent
		}
		ordinal[stage]++
		state := TaskState{Key: fmt.Sprintf("%s/%d", stage, ordinal[stage]), Status: t.Status}
		if c, ok := changed[t.ID]; ok && haveRoutes {
			state.Changed = &c
		}
		rec.Tasks = append(rec.Tasks, state)
		retries += t.Retries
		if t.Target != nil && t.Target.Model != "" {
			models[t.Target.Backend+"/"+t.Target.Model] = true
		}
		if blocksRun(t.Status) {
			blocking[stage] = true
		}
		if stage == "fetch-pr" {
			rec.BaseSHA, rec.HeadSHA = frozenSHAs(t.Output)
		}
	}
	rec.Retries = &retries
	for m := range models {
		rec.Models = append(rec.Models, m)
	}
	sort.Strings(rec.Models)
	if rec.Outcome != "completed" {
		rec.BlockedReason = appendReason(rec.StopReason, rec.BlockedReason)
		// Two stopped stages do not say which one stopped the run, so the
		// stage stays unknown.
		if len(blocking) == 1 {
			for stage := range blocking {
				rec.BlockedStage = stage
			}
		}
	} else {
		rec.BlockedReason = ""
	}

	if trace != nil {
		tokens, err := traceTokens(trace, rep.RunID)
		if err != nil {
			return Record{}, err
		}
		rec.TotalTokens = tokens
	}
	return rec, nil
}

// blocksRun reports whether a task status means the task itself stopped. A
// skipped task, or one that never ran or was still running, was stopped by
// something else.
func blocksRun(status string) bool {
	switch status {
	case "blocked", "error", "protocol_incomplete":
		return true
	}
	return false
}

func appendReason(reason, more string) string {
	if reason == "" || more == "" {
		return reason + more
	}
	return reason + "/" + more
}

func bindInput(rec *Record, name string, value json.RawMessage) error {
	switch name {
	case "pr.target":
		var t struct {
			Repository string `json:"repository"`
			Number     int    `json:"number"`
		}
		if err := json.Unmarshal(value, &t); err != nil {
			return fmt.Errorf("decoding pr.target: %w", err)
		}
		if t.Repository != "" && t.Number > 0 {
			rec.Target = fmt.Sprintf("%s#%d", t.Repository, t.Number)
		}
	case "pr.publish-review":
		var published bool
		if err := json.Unmarshal(value, &published); err != nil {
			return fmt.Errorf("decoding pr.publish-review: %w", err)
		}
		rec.Published = &published
	case "pr.review-models":
		if err := json.Unmarshal(value, &rec.ReviewModels); err != nil {
			return fmt.Errorf("decoding pr.review-models: %w", err)
		}
	}
	return nil
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// frozenSHAs reads the base and head the review actually froze. Each is
// checked on its own, and one that is not a full lowercase SHA stays empty.
func frozenSHAs(output string) (base, head string) {
	var out struct {
		Outputs struct {
			Scope struct {
				BaseSHA string `json:"base_sha"`
				HeadSHA string `json:"head_sha"`
			} `json:"scope"`
		} `json:"outputs"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(output)), &out) != nil {
		return "", ""
	}
	if fullSHA.MatchString(out.Outputs.Scope.BaseSHA) {
		base = out.Outputs.Scope.BaseSHA
	}
	if fullSHA.MatchString(out.Outputs.Scope.HeadSHA) {
		head = out.Outputs.Scope.HeadSHA
	}
	return base, head
}

// traceTokens sums the provider usage of the trace of run runID. It returns
// nil when no settled invocation reported usage, because that is unknown
// rather than zero.
func traceTokens(trace []byte, runID string) (*int64, error) {
	var t savedTrace
	if err := json.Unmarshal(trace, &t); err != nil {
		return nil, fmt.Errorf("decoding trace: %w", err)
	}
	if t.Data.RunID == "" {
		return nil, fmt.Errorf("the trace names no run, so it cannot be matched to run %s", runID)
	}
	if t.Data.RunID != runID {
		return nil, fmt.Errorf("the trace belongs to run %s, not to run %s of the report", t.Data.RunID, runID)
	}
	var total int64
	found := false
	for _, e := range t.Data.Entries {
		if e.Kind == "provider_invocation_settled" && e.Invocation != nil && e.Invocation.Usage != nil {
			total += e.Invocation.Usage.TotalTokens
			found = true
		}
	}
	if !found {
		return nil, nil
	}
	return &total, nil
}
