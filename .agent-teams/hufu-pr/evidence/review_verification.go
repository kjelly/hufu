package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kjelly/hufu/internal/actionstate"
)

const (
	collectFindingContext = "collect_finding_context"
	finishFindingReview   = "finish_finding_review"
)

type reviewSourceView struct {
	Version           int            `json:"version"`
	Tasks             []reviewSource `json:"tasks"`
	ArtifactDirectory string         `json:"artifact_data_directory"`
}

type reviewSource struct {
	ID              string   `json:"ID"`
	ContractID      string   `json:"contract_id"`
	EvidenceFrom    []string `json:"evidence_from"`
	VerifiedResult  bool     `json:"verified_result"`
	ResultError     string   `json:"result_error"`
	VerifiedOutputs bool     `json:"verified_outputs"`
	Binding         *struct {
		SourceArtifactID string            `json:"source_artifact_id"`
		ItemKey          string            `json:"item_key"`
		Bindings         map[string]string `json:"bindings"`
		SourceArtifact   struct {
			TaskID string `json:"task_id"`
		} `json:"source_artifact"`
	} `json:"workset_binding"`
	Result *struct {
		Outputs map[string]json.RawMessage `json:"runtime_outputs"`
		Payload *struct {
			Value json.RawMessage `json:"value"`
		} `json:"structured_payload"`
	} `json:"typed_result"`
}

type codeLocation struct {
	Path  string      `json:"path"`
	Side  string      `json:"side"`
	Line  json.Number `json:"line,omitempty"`
	Match string      `json:"match,omitempty"`
}

type finding struct {
	Path     string         `json:"path"`
	Side     string         `json:"side,omitempty"`
	Line     json.Number    `json:"line,omitempty"`
	Summary  string         `json:"summary"`
	Detail   string         `json:"detail"`
	Severity string         `json:"severity"`
	Context  []codeLocation `json:"context,omitempty"`
}

// JSON Schema accepts any exact integer spelling, including 1.0 and 1e0.
func sourceLine(number json.Number) (int, bool) {
	if number == "" {
		return 0, true
	}
	line, err := number.Float64()
	if err != nil || line < 1 || line > 2147483647 {
		return 0, false
	}
	return int(line), line == float64(int(line))
}

type reviewCandidate struct {
	ID    string  `json:"id"`
	Model string  `json:"model"`
	Item  finding `json:"finding"`
}

func runFindingAction(ctx context.Context, kind, payload, workspace, taskID string) (result, error) {
	var arguments struct {
		Target        target `json:"target"`
		VerifierModel string `json:"verifier_model"`
	}
	if err := json.Unmarshal([]byte(payload), &arguments); err != nil {
		return result{}, fmt.Errorf("invalid finding verification action payload")
	}
	if err := arguments.Target.validate(); err != nil {
		return result{}, err
	}
	data, err := actionstate.ActionSources(ctx)
	if err != nil {
		return result{}, fmt.Errorf("read receipt-verified PR sources: %w", err)
	}
	var view reviewSourceView
	if err := json.Unmarshal(data, &view); err != nil || view.Version != 1 {
		return result{}, fmt.Errorf("invalid PR source view")
	}
	contract := "collect-finding-context"
	if kind == finishFindingReview {
		contract = "finish-finding-review"
	}
	current, err := view.unique(contract)
	if err != nil || current.ID != taskID {
		return result{}, fmt.Errorf("finding verification action does not match its contract occurrence")
	}
	scope, discovery, err := reviewCandidates(view, arguments.Target)
	if err != nil {
		return result{}, err
	}
	if kind == collectFindingContext {
		if !sameReviewSources(current.EvidenceFrom, discovery.SourceIDs) {
			return result{}, fmt.Errorf("context collection must bind the frozen fetch task and every accepted discovery task")
		}
		verifier := canonicalReviewModel(arguments.VerifierModel)
		if arguments.VerifierModel != "" && (verifier == "" || scope.Requested.Action != operationReview) {
			return result{}, fmt.Errorf("pr.verifier-model requires a backend-qualified model and the review action")
		}
		var changes []changedFile
		if len(discovery.Candidates) > 0 {
			fetch, err := view.unique("fetch-pr")
			if err != nil {
				return result{}, err
			}
			changes, err = readFrozenChanges(view.ArtifactDirectory, fetch.Result.Outputs["frozen_changes"], scope)
			if err != nil {
				return result{}, err
			}
		}
		return prepareFindingContext(ctx, workspace, scope, changes, discovery.Candidates, verifier, runGitHub)
	}
	return completeFindingReview(view, current, scope, discovery)
}

func (view reviewSourceView) unique(contract string) (reviewSource, error) {
	var found reviewSource
	for _, source := range view.Tasks {
		if source.ContractID != contract {
			continue
		}
		if found.ID != "" {
			return reviewSource{}, fmt.Errorf("multiple occurrences of %s", contract)
		}
		found = source
	}
	if found.ID == "" {
		return reviewSource{}, fmt.Errorf("missing %s occurrence", contract)
	}
	return found, nil
}

type discoveryResults struct {
	GapLabels   map[string]string
	Labels      map[string]string
	SourceIDs   []string
	Candidates  []reviewCandidate
	Report      string
	Limitations []string
}

func sameReviewSources(actual, expected []string) bool {
	if len(actual) != len(expected) {
		return false
	}
	ids := make(map[string]bool, len(expected))
	for _, id := range expected {
		ids[id] = true
	}
	for _, id := range actual {
		if !ids[id] {
			return false
		}
		delete(ids, id)
	}
	return len(ids) == 0
}

func reviewCandidates(view reviewSourceView, requested target) (prScope, discoveryResults, error) {
	var scope prScope
	var discovery discoveryResults
	fetch, err := view.unique("fetch-pr")
	if err != nil || !fetch.VerifiedOutputs || fetch.Result == nil ||
		json.Unmarshal(fetch.Result.Outputs["scope"], &scope) != nil ||
		scope.Requested != requested || !scope.Satisfied ||
		!gitSHA.MatchString(scope.HeadSHA) || !gitSHA.MatchString(scope.BaseSHA) {
		return scope, discovery, fmt.Errorf("review source differs from the frozen PR scope")
	}
	models, err := reviewModelTargets(requested.Action, scope.ReviewModels)
	if err != nil {
		return scope, discovery, err
	}
	expected := len(models)
	if expected == 0 {
		expected = 1
	}
	seen := map[string]bool{}
	discovery.SourceIDs = append(discovery.SourceIDs, fetch.ID)
	for _, source := range view.Tasks {
		if source.ContractID != "analyze-pr" {
			continue
		}
		if !source.VerifiedResult {
			return scope, discovery, fmt.Errorf("review task %s lacks a verified result: %s", source.ID, source.ResultError)
		}
		if source.Result == nil || source.Result.Payload == nil {
			return scope, discovery, fmt.Errorf("review task %s has no structured report", source.ID)
		}
		if !sameReviewSources(source.EvidenceFrom, []string{fetch.ID}) || source.Binding == nil || source.Binding.SourceArtifact.TaskID != fetch.ID ||
			source.Binding.Bindings["pr_url"] != scope.URL || source.Binding.Bindings["pr_action"] != requested.Action ||
			source.Binding.Bindings["report_language"] != requested.reportLanguage() {
			return scope, discovery, fmt.Errorf("review task %s does not belong to the frozen PR workset", source.ID)
		}
		model := source.Binding.Bindings["review_model"]
		key := fmt.Sprintf("%s#%d", requested.Repository, requested.Number)
		if len(models) > 0 {
			index := -1
			for i, selected := range models {
				if selected == model {
					index = i
				}
			}
			if index < 0 {
				return scope, discovery, fmt.Errorf("review task %s uses a model outside the frozen selection", source.ID)
			}
			key = fmt.Sprintf("%s/model-%d", key, index+1)
		}
		if source.Binding.ItemKey != key || seen[key] || (len(models) == 0 && model != "") {
			return scope, discovery, fmt.Errorf("review task %s has an unexpected or repeated workset item", source.ID)
		}
		seen[key] = true
		var report struct {
			Findings    []finding         `json:"findings"`
			Report      string            `json:"report"`
			Limitations []string          `json:"limitations"`
			Labels      map[string]string `json:"labels"`
			GapLabels   map[string]string `json:"gap_labels"`
		}
		if err := json.Unmarshal(source.Result.Payload.Value, &report); err != nil {
			return scope, discovery, fmt.Errorf("read findings from review task %s: %w", source.ID, err)
		}
		if requested.Action != operationReview && len(report.Findings) != 0 {
			return scope, discovery, fmt.Errorf("non-review action returned review findings")
		}
		discovery.SourceIDs = append(discovery.SourceIDs, source.ID)
		discovery.Limitations = append(discovery.Limitations, report.Limitations...)
		if requested.reportLanguage() != "en" && (discovery.Labels == nil || len(models) == 0 || model == models[0]) {
			discovery.Labels = report.Labels
			discovery.GapLabels = report.GapLabels
		}
		if requested.Action != operationReview {
			discovery.Report = report.Report
		}
		for index, item := range report.Findings {
			discovery.Candidates = append(discovery.Candidates, reviewCandidate{
				ID: fmt.Sprintf("%s/%d", source.ID, index), Model: model, Item: item,
			})
		}
	}
	if len(seen) != expected {
		return scope, discovery, fmt.Errorf("accepted PR reviews: got %d, want %d", len(seen), expected)
	}
	return scope, discovery, nil
}

type findingDecision struct {
	ID          string   `json:"id"`
	Disposition string   `json:"disposition"`
	Title       string   `json:"title,omitempty"`
	Reason      string   `json:"reason"`
	Trigger     string   `json:"trigger,omitempty"`
	Impact      string   `json:"impact,omitempty"`
	Evidence    []string `json:"evidence"`
}

func completeFindingReview(view reviewSourceView, current reviewSource, scope prScope, discovery discoveryResults) (result, error) {
	collector, err := view.unique("collect-finding-context")
	if err != nil || !collector.VerifiedOutputs || collector.Result == nil ||
		!sameReviewSources(collector.EvidenceFrom, discovery.SourceIDs) {
		return result{}, fmt.Errorf("finding verification has no receipt-verified context collection")
	}
	var count int
	if json.Unmarshal(collector.Result.Outputs["finding_count"], &count) != nil || count != len(discovery.Candidates) {
		return result{}, fmt.Errorf("finding verification count differs from accepted discovery")
	}
	reviewSources := []string{collector.ID}
	decisions := map[string]findingDecision{}
	if count > 0 {
		var plan findingPlan
		if json.Unmarshal(collector.Result.Outputs["finding_plan"], &plan) != nil ||
			plan.HeadSHA != scope.HeadSHA || plan.BaseSHA != scope.BaseSHA || plan.ManifestID == "" ||
			plan.Language != scope.Requested.reportLanguage() {
			return result{}, fmt.Errorf("finding verification has no receipt-verified context plan")
		}
		decisions, err = collectFindingDecisions(view, collector.ID, plan)
		if err != nil {
			return result{}, err
		}
		for _, source := range view.Tasks {
			if source.ContractID == "verify-findings" {
				reviewSources = append(reviewSources, source.ID)
			}
		}
	}
	if !sameReviewSources(current.EvidenceFrom, reviewSources) {
		return result{}, fmt.Errorf("completion must bind the context task and every accepted verification task")
	}
	text, err := renderFindingReview(scope, discovery, decisions)
	if err != nil {
		return result{}, err
	}
	return result{Outputs: map[string]any{"review_completion": map[string]any{"passed": true, "report": text}}}, nil
}

func collectFindingDecisions(view reviewSourceView, collectorID string, plan findingPlan) (map[string]findingDecision, error) {
	decisions := map[string]findingDecision{}
	seen := map[string]bool{}
	for _, source := range view.Tasks {
		if source.ContractID != "verify-findings" {
			continue
		}
		if !source.VerifiedResult || source.Result == nil || source.Result.Payload == nil ||
			!sameReviewSources(source.EvidenceFrom, []string{collectorID}) || source.Binding == nil || source.Binding.SourceArtifact.TaskID != collectorID ||
			source.Binding.SourceArtifactID != plan.ManifestID || source.Binding.Bindings["verifier_model"] != plan.VerifierModel ||
			source.Binding.Bindings["report_language"] != plan.Language {
			return nil, fmt.Errorf("finding verification task %s has no accepted result for this plan", source.ID)
		}
		key := source.Binding.ItemKey
		batch, ok := plan.Batches[key]
		if !ok || seen[key] {
			return nil, fmt.Errorf("unexpected or repeated finding verification batch %s", key)
		}
		seen[key] = true
		var report struct {
			Decisions []findingDecision `json:"decisions"`
		}
		if err := json.Unmarshal(source.Result.Payload.Value, &report); err != nil || len(report.Decisions) != len(batch) {
			return nil, fmt.Errorf("finding verification batch %s did not return one decision per candidate", key)
		}
		for _, decision := range report.Decisions {
			evidence, exists := batch[decision.ID]
			if !exists || decisions[decision.ID].ID != "" || !validFindingDecision(decision, evidence) {
				return nil, fmt.Errorf("invalid, repeated or unsupported decision for finding %s", decision.ID)
			}
			decisions[decision.ID] = decision
		}
	}
	if len(seen) != len(plan.Batches) || len(seen) == 0 {
		return nil, fmt.Errorf("finding verification batches are incomplete")
	}
	return decisions, nil
}

func validFindingDecision(decision findingDecision, evidence plannedFinding) bool {
	if strings.TrimSpace(decision.Reason) == "" || len(decision.Evidence) != 1 || decision.Evidence[0] != evidence.ArtifactID {
		return false
	}
	switch decision.Disposition {
	case "inconclusive":
		return true
	case "actionable":
		return evidence.Complete && strings.TrimSpace(decision.Title) != "" &&
			strings.TrimSpace(decision.Trigger) != "" && strings.TrimSpace(decision.Impact) != ""
	case "low_priority", "refuted":
		return evidence.Complete
	default:
		return false
	}
}
