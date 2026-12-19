package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func findingContract(kind string) string {
	switch kind {
	case "prepare_followup":
		return "prepare-followup"
	case "prepare_discovery":
		return "prepare-discovery"
	case collectFindingContext:
		return "collect-finding-context"
	case finishFindingReview:
		return "finish-finding-review"
	case "collect_more_1":
		return "collect-more-1"
	case "collect_more_2":
		return "collect-more-2"
	}
	return ""
}

// Charge lookup time across actions, excluding time spent waiting for a model.
type lookupBudget struct {
	Files     int           `json:"files"`
	Requests  int           `json:"requests"`
	Remaining time.Duration `json:"remaining_ns"`
	MergeBase string        `json:"merge_base,omitempty"`
}

func (reader *contextReader) budget() lookupBudget {
	remaining := sourceTimeBudget
	if !reader.sourceDeadline.IsZero() {
		remaining = time.Until(reader.sourceDeadline)
		if remaining < 0 {
			remaining = 0
		}
	}
	return lookupBudget{Files: reader.priorFiles + len(reader.files), Requests: reader.sourceRequests, Remaining: remaining, MergeBase: reader.comparisonBaseSHA}
}

func readEvidenceBlob(directory, id string, limit int) ([]byte, error) {
	if directory == "" || len(id) != 71 || id[:7] != "sha256-" {
		return nil, fmt.Errorf("invalid finding context reference")
	}
	if _, err := hex.DecodeString(id[7:]); err != nil {
		return nil, err
	}
	name := filepath.Join(directory, id)
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, fmt.Errorf("invalid prior finding artifact")
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	digest := sha256.Sum256(data)
	if err != nil || len(data) > limit || hex.EncodeToString(digest[:]) != id[7:] {
		return nil, fmt.Errorf("evidence digest mismatch")
	}
	return data, nil
}

// Each pass augments the last receipt-bound artifact. Never refetch or
// reconstruct previously observed source from the model's description.
func priorContext(directory, id string, scope prScope, candidate string, round int) (findingContext, error) {
	var source findingContext
	data, err := readEvidenceBlob(directory, id, maxEvidenceBytes)
	if err != nil || json.Unmarshal(data, &source) != nil || source.HeadSHA != scope.HeadSHA || source.BaseSHA != scope.BaseSHA ||
		source.PRURL != scope.URL || source.Candidate.ID != candidate || source.Round != round || len(source.Excerpts) == 0 {
		return source, fmt.Errorf("prior finding artifact differs from accepted evidence")
	}
	return source, nil
}

type followupState struct {
	discovery discoveryResults
	plan      findingPlan
	sources   []string
	decisions map[string]findingDecision
}

func (state *followupState) advance(ctx context.Context, view reviewSourceView, current reviewSource, scope prScope, discovery discoveryResults, workspace string, run githubCommand) (result, error) {
	allSources := append([]string{}, state.sources...)
	for round := 1; round <= 2; round++ {
		collect := fmt.Sprintf("collect-more-%d", round)
		verify := fmt.Sprintf("recheck-%d", round)
		var selected []reviewCandidate
		for _, candidate := range discovery.Candidates {
			if len(state.decisions[candidate.ID].Requests) > 0 {
				selected = append(selected, candidate)
			}
		}
		collector, err := view.unique(collect)
		if err != nil || !sameReviewSources(collector.EvidenceFrom, state.sources) {
			return result{}, fmt.Errorf("missing requested %s with its accepted sources", collect)
		}
		if current.ID == collector.ID {
			if len(selected) == 0 {
				return result{Outputs: map[string]any{"finding_count": 0}}, nil
			}
			return state.collect(ctx, workspace, scope, selected, view.ArtifactDirectory, round, run)
		}
		if err := state.accept(view, collector, verify, selected); err != nil {
			return result{}, err
		}
		allSources = append(allSources, state.sources...)
	}
	if !sameReviewSources(current.EvidenceFrom, allSources) {
		return result{}, fmt.Errorf("completion must bind every collection and verification task")
	}
	if current.ContractID != "finish-finding-review" {
		return result{}, fmt.Errorf("unrequested finding collection")
	}
	return finishDecisionsForRun(scope, discovery, state.decisions, view.InputRunID)
}

func (state *followupState) collect(ctx context.Context, workspace string, scope prScope, selected []reviewCandidate, directory string, round int, run githubCommand) (result, error) {
	budget := state.plan.Budget
	reader := contextReader{scope: scope, workspace: workspace, run: run, files: make(map[contextFileKey]contextFile),
		changes: state.discovery.Changes, inherited: state.discovery.Sources, priorFiles: budget.Files, sourceRequests: budget.Requests, sourceDeadline: time.Now().Add(budget.Remaining),
		comparisonBaseSHA: budget.MergeBase, comparisonChecked: budget.MergeBase != "",
		previous: make(map[string]findingContext), requests: make(map[string][]codeLocation)}
	for _, candidate := range selected {
		decision := state.decisions[candidate.ID]
		source, err := priorContext(directory, decision.Evidence[0], scope, candidate.ID, round-1)
		if err != nil {
			return result{}, err
		}
		reader.previous[candidate.ID] = source
		reader.requests[candidate.ID] = decision.Requests
	}
	plan := state.plan
	plan.Batches = make(map[string]map[string]plannedFinding)
	return reader.workset(ctx, selected, plan, len(selected))
}

func (state *followupState) accept(view reviewSourceView, collector reviewSource, verify string, selected []reviewCandidate) error {
	var plan findingPlan
	var count int
	if !collector.VerifiedOutputs || collector.Result == nil ||
		json.Unmarshal(collector.Result.Outputs["finding_count"], &count) != nil || count != len(selected) {
		return fmt.Errorf("invalid follow-up collection count")
	}
	state.sources = []string{collector.ID}
	for _, task := range view.Tasks {
		if task.ContractID == verify {
			state.sources = append(state.sources, task.ID)
		}
	}
	if count == 0 {
		if len(state.sources) != 1 || collector.Result.Outputs["finding_plan"] != nil {
			return fmt.Errorf("unexpected workset for empty follow-up")
		}
		return nil
	}
	if json.Unmarshal(collector.Result.Outputs["finding_plan"], &plan) != nil ||
		plan.ManifestID == "" || plan.HeadSHA != state.plan.HeadSHA || plan.BaseSHA != state.plan.BaseSHA ||
		plan.VerifierModel != state.plan.VerifierModel || plan.Language != state.plan.Language || len(plan.Batches) > maxVerificationBatches {
		return fmt.Errorf("invalid follow-up verification plan")
	}
	decisions, err := collectFindingDecisions(view, collector.ID, plan, verify)
	if err != nil {
		return err
	}
	if len(decisions) != count {
		return fmt.Errorf("follow-up decision count mismatch")
	}
	for _, candidate := range selected {
		decision, ok := decisions[candidate.ID]
		if !ok {
			return fmt.Errorf("follow-up omitted requested candidate %s", candidate.ID)
		}
		state.decisions[candidate.ID] = decision
	}
	state.plan = plan
	return nil
}
