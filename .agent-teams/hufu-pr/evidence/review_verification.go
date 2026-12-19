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
	InputRunID        string         `json:"input_run_id"`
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
	Hypothesis string      `json:"hypothesis,omitempty"`
	Path       string      `json:"path"`
	Side       string      `json:"side"`
	Line       json.Number `json:"line,omitempty"`
	Match      string      `json:"match,omitempty"`
}

type finding struct {
	Evidence []string       `json:"evidence,omitempty"`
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

type candidateCounterEvidence struct {
	SourceTaskID string         `json:"-"`
	Summary      string         `json:"summary"`
	Locations    []codeLocation `json:"locations"`
	Evidence     []string       `json:"evidence"`
}

type reviewCandidate struct {
	Aliases         []candidateOrigin          `json:"aliases,omitempty"`
	ID              string                     `json:"id"`
	Model           string                     `json:"model"`
	Item            finding                    `json:"finding"`
	CounterEvidence []candidateCounterEvidence `json:"-"`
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
	contract := findingContract(kind)
	current, err := view.unique(contract)
	if err != nil || current.ID != taskID {
		return result{}, fmt.Errorf("finding verification action does not match its contract occurrence")
	}
	scope, discovery, err := reviewCandidates(view, arguments.Target)
	if err != nil {
		return result{}, err
	}
	if kind == "prepare_followup" {
		if err := bindIntegration(view, scope, &discovery, false); err != nil {
			return result{}, err
		}
	}
	if kind == "prepare_discovery" || kind == "prepare_followup" {
		if !sameReviewSources(current.EvidenceFrom, discovery.SourceIDs) {
			return result{}, fmt.Errorf("discovery must bind every accepted part")
		}
		if discoveryRequired(scope, discovery) {
			fetch, err := view.unique("fetch-pr")
			if err != nil {
				return result{}, err
			}
			discovery.Changes, err = readFrozenChanges(view.ArtifactDirectory, fetch.Result.Outputs["frozen_changes"], scope)
			if err != nil {
				return result{}, err
			}
		}
		return prepareDiscovery(ctx, workspace, scope, discovery, runGitHub)
	}
	if err := bindDiscovery(view, scope, &discovery); err != nil {
		return result{}, err
	}
	if len(discovery.Candidates) > 0 && (kind == collectFindingContext || kind == "collect_more_1" || kind == "collect_more_2") {
		fetch, err := view.unique("fetch-pr")
		if err != nil {
			return result{}, err
		}
		discovery.Changes, err = readFrozenChanges(view.ArtifactDirectory, fetch.Result.Outputs["frozen_changes"], scope)
		if err != nil {
			return result{}, err
		}
	}
	if kind == collectFindingContext {
		if !sameReviewSources(current.EvidenceFrom, discovery.SourceIDs) {
			return result{}, fmt.Errorf("context collection must bind the frozen fetch task and every accepted discovery task")
		}
		verifier := canonicalReviewModel(arguments.VerifierModel)
		if arguments.VerifierModel != "" && (verifier == "" || scope.Requested.Action != operationReview) {
			return result{}, fmt.Errorf("pr.verifier-model requires a backend-qualified model and the review action")
		}
		return prepareFindingContext(ctx, workspace, scope, discovery.Changes, discovery.Candidates, verifier, runGitHub, discovery.Budget, discovery.Sources)
	}

	return processReview(ctx, view, current, scope, discovery, workspace, runGitHub)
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

type discoveryPart struct {
	ContextStatus string
	Issues        []reviewLimitation
	Requests      []codeLocation
	Findings      []finding
	Key           string
	Part          string
	Model         string
	Report        string
}

type discoveryResults struct {
	Sources        []sourceExcerpt
	Changes        []changedFile
	Followup       bool
	Supplemental   []integrationRequest
	PriorFindings  []finding
	Impacts        map[string][]string
	Budget         lookupBudget
	Integration    string
	CollectionGaps []string

	GapLabels   map[string]string
	Labels      map[string]string
	SourceIDs   []string
	Parts       []discoveryPart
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

type expectedReviewPass struct {
	part  string
	model string
}

func expectedReviewPasses(requested target, scope prScope) (map[string]expectedReviewPass, []string, string, error) {
	models, err := reviewModelTargets(requested.Action, scope.ReviewModels)
	if err != nil {
		return nil, nil, "", err
	}
	if len(models) == 0 {
		models = []string{""}
	}
	expected := make(map[string]expectedReviewPass, scope.EvidenceParts*len(models))
	orderedKeys := make([]string, 0, scope.EvidenceParts*len(models))
	for part := 1; part <= scope.EvidenceParts; part++ {
		partKey := fmt.Sprintf("%s#%d", requested.Repository, requested.Number)
		if scope.EvidenceParts > 1 {
			partKey = fmt.Sprintf("%s/part-%d", partKey, part)
		}
		partLabel := evidencePartBinding(part, scope.EvidenceParts)
		for modelIndex, model := range models {
			key := partKey
			if model != "" {
				key = fmt.Sprintf("%s/model-%d", partKey, modelIndex+1)
			}
			expected[key] = expectedReviewPass{part: partLabel, model: model}
			orderedKeys = append(orderedKeys, key)
		}
	}
	return expected, orderedKeys, models[0], nil
}

func validateAnalyzePRSource(source reviewSource, fetchID string, scope prScope, requested target, expected map[string]expectedReviewPass, seen map[string]bool) (string, expectedReviewPass, error) {
	if !source.VerifiedResult {
		return "", expectedReviewPass{}, fmt.Errorf("review task %s lacks a verified result: %s", source.ID, source.ResultError)
	}
	if source.Result == nil || source.Result.Payload == nil {
		return "", expectedReviewPass{}, fmt.Errorf("review task %s has no structured report", source.ID)
	}
	if (len(source.EvidenceFrom) > 0 && !sameReviewSources(source.EvidenceFrom, []string{fetchID})) ||
		source.Binding == nil || source.Binding.SourceArtifact.TaskID != fetchID ||
		source.Binding.Bindings["pr_url"] != scope.URL || source.Binding.Bindings["pr_action"] != requested.Action {
		return "", expectedReviewPass{}, fmt.Errorf("review task %s does not belong to the frozen PR workset", source.ID)
	}
	key := source.Binding.ItemKey
	want, ok := expected[key]
	model := source.Binding.Bindings["review_model"]
	if !ok || seen[key] || model != want.model || source.Binding.Bindings["evidence_part"] != want.part {
		return "", expectedReviewPass{}, fmt.Errorf("review task %s has an unexpected or repeated workset item", source.ID)
	}
	return key, want, nil
}

func reviewCandidates(view reviewSourceView, requested target) (prScope, discoveryResults, error) {
	var scope prScope
	var discovery discoveryResults
	fetch, err := view.unique("fetch-pr")
	if err != nil || !fetch.VerifiedOutputs || fetch.Result == nil ||
		json.Unmarshal(fetch.Result.Outputs["scope"], &scope) != nil ||
		scope.Requested != requested || !scope.Satisfied ||
		!gitSHA.MatchString(scope.HeadSHA) || !gitSHA.MatchString(scope.BaseSHA) ||
		scope.EvidenceParts < 1 || scope.EvidenceParts > maxReviewParts {
		return scope, discovery, fmt.Errorf("review source differs from the frozen PR scope")
	}
	expected, orderedKeys, primaryModel, err := expectedReviewPasses(requested, scope)
	if err != nil {
		return scope, discovery, err
	}
	seen := map[string]bool{}
	partsByKey := make(map[string]discoveryPart, len(expected))
	candidatesByKey := make(map[string][]reviewCandidate, len(expected))
	discovery.SourceIDs = append(discovery.SourceIDs, fetch.ID)
	for _, source := range view.Tasks {
		if source.ContractID != "analyze-pr" {
			continue
		}
		key, want, err := validateAnalyzePRSource(source, fetch.ID, scope, requested, expected, seen)
		if err != nil {
			return scope, discovery, err
		}
		seen[key] = true
		var report struct {
			ContextStatus string             `json:"context_status"`
			Requests      []codeLocation     `json:"requests"`
			Status        string             `json:"report_status"`
			Findings      []finding          `json:"findings"`
			Report        string             `json:"report"`
			Limitations   []reviewLimitation `json:"limitations"`
			Labels        map[string]string  `json:"labels"`
			GapLabels     map[string]string  `json:"gap_labels"`
		}
		if err := json.Unmarshal(source.Result.Payload.Value, &report); err != nil {
			return scope, discovery, fmt.Errorf("read findings from review task %s: %w", source.ID, err)
		}
		if report.Status != "" && report.Status != "delivered" {
			return scope, discovery, fmt.Errorf("review task %s was not delivered", source.ID)
		}
		if len(report.Requests) > 2 || (requested.Action != operationReview && (len(report.Findings) != 0 || len(report.Requests) > 0)) {
			return scope, discovery, fmt.Errorf("unsupported discovery requests or findings")
		}
		discovery.SourceIDs = append(discovery.SourceIDs, source.ID)

		partsByKey[key] = discoveryPart{
			Findings: report.Findings, Requests: report.Requests, Key: key, Part: want.part, Model: want.model, Report: report.Report, Issues: report.Limitations, ContextStatus: report.ContextStatus,
		}
		if effectiveResponseLanguage(scope) != "en" && len(report.Labels) > 0 && (discovery.Labels == nil || want.model == primaryModel) {
			discovery.Labels = report.Labels
			discovery.GapLabels = report.GapLabels
		}
		if requested.Action != operationReview {
			discovery.Report = report.Report
		}
		for index, item := range report.Findings {
			item.Evidence = nil
			candidatesByKey[key] = append(candidatesByKey[key], reviewCandidate{
				ID: fmt.Sprintf("%s/%d", source.ID, index), Model: want.model, Item: item,
			})
		}
	}
	if len(seen) != len(expected) {
		return scope, discovery, fmt.Errorf("accepted PR reviews: got %d, want %d", len(seen), len(expected))
	}
	discovery.Parts = make([]discoveryPart, 0, len(orderedKeys))
	for _, key := range orderedKeys {
		discovery.Parts = append(discovery.Parts, partsByKey[key])
		discovery.addLimitations(scope, partsByKey[key].Issues)
		discovery.Candidates = append(discovery.Candidates, candidatesByKey[key]...)
	}
	return scope, discovery, nil
}

type findingDecision struct {
	RefutesAnchor bool           `json:"refutes_anchor,omitempty"`
	Requests      []codeLocation `json:"requests,omitempty"`
	ID            string         `json:"id"`
	Disposition   string         `json:"disposition"`
	Title         string         `json:"title,omitempty"`
	Reason        string         `json:"reason"`
	Trigger       string         `json:"trigger,omitempty"`
	Impact        string         `json:"impact,omitempty"`
	Evidence      []string       `json:"evidence"`
}

func processReview(ctx context.Context, view reviewSourceView, current reviewSource, scope prScope, discovery discoveryResults, workspace string, run githubCommand) (result, error) {
	collector, err := view.unique("collect-finding-context")
	if err != nil || !collector.VerifiedOutputs || collector.Result == nil ||
		!sameReviewSources(collector.EvidenceFrom, discovery.SourceIDs) {
		return result{}, fmt.Errorf("finding verification has no receipt-verified context collection")
	}
	var count int
	if json.Unmarshal(collector.Result.Outputs["finding_count"], &count) != nil || count != len(discovery.Candidates) {
		return result{}, fmt.Errorf("finding verification count differs from accepted discovery")
	}
	_, omitted := selectVerificationCandidates(discovery.Candidates)
	reviewSources := []string{collector.ID}
	decisions := map[string]findingDecision{}
	var plan findingPlan
	if count > 0 {
		if json.Unmarshal(collector.Result.Outputs["finding_plan"], &plan) != nil ||
			plan.HeadSHA != scope.HeadSHA || plan.BaseSHA != scope.BaseSHA || plan.ManifestID == "" ||
			plan.Language != effectiveResponseLanguage(scope) ||
			plan.OmittedCount != omitted || len(plan.Batches) > maxVerificationBatches {
			return result{}, fmt.Errorf("finding verification has no receipt-verified context plan")
		}
		decisions, err = collectFindingDecisions(view, collector.ID, plan, "verify-findings")
		if err != nil {
			return result{}, err
		}
		for _, source := range view.Tasks {
			if source.ContractID == "verify-findings" {
				reviewSources = append(reviewSources, source.ID)
			}
		}
	}
	state := followupState{discovery: discovery, plan: plan, sources: reviewSources, decisions: decisions}
	return state.advance(ctx, view, current, scope, discovery, workspace, run)
}

func finishDecisions(scope prScope, discovery discoveryResults, decisions map[string]findingDecision) (result, error) {
	return finishDecisionsForRun(scope, discovery, decisions, "")
}

func finishDecisionsForRun(scope prScope, discovery discoveryResults, decisions map[string]findingDecision, inputRunID string) (result, error) {
	text, err := renderFindingReviewForRun(scope, discovery, decisions, inputRunID)
	if err != nil {
		return result{}, err
	}
	detail, err := renderFindingReviewDetail(scope, discovery, decisions)
	if err != nil {
		return result{}, err
	}
	return result{Outputs: map[string]any{"review_completion": map[string]any{
		"passed":        true,
		"report":        text,
		"detail_report": detail,
	}}}, nil
}

func collectFindingDecisions(view reviewSourceView, collectorID string, plan findingPlan, contract string) (map[string]findingDecision, error) {
	decisions := map[string]findingDecision{}
	seen := map[string]bool{}
	for _, source := range view.Tasks {
		if source.ContractID != contract {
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
	if len(decision.Requests) > 2 || (len(decision.Requests) > 0 && decision.Disposition != "inconclusive") {
		return false
	}
	if decision.RefutesAnchor && decision.Disposition != "refuted" {
		return false
	}
	switch decision.Disposition {
	case "inconclusive":
		return true
	case "actionable":
		return evidence.Complete && strings.TrimSpace(decision.Title) != "" &&
			strings.TrimSpace(decision.Trigger) != "" && strings.TrimSpace(decision.Impact) != ""
	case "low_priority":
		return evidence.Complete && strings.TrimSpace(decision.Trigger) != "" && strings.TrimSpace(decision.Impact) != ""
	case "refuted":
		return evidence.Complete || (evidence.AnchorVerified && decision.RefutesAnchor) || evidence.CounterEvidenceVerified
	default:
		return false
	}
}
