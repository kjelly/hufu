package main

import (
	"encoding/json"
	"fmt"
)

type finishSource struct {
	TaskID string `json:"task_id"`
	Hash   string `json:"payload_sha256"`
}

// selectFinishReviewSources derives the evidence sources of finish-finding-review
// from accepted results: the finding context collection, plus every
// verify-findings batch when the collection reported findings. The runtime binds
// the returned list as evidence_from; the coordinator never supplies it.
func selectFinishReviewSources(view reviewSourceView, raw []byte, scope prScope, discovery discoveryResults) (result, error) {
	var hashed struct {
		Tasks []struct {
			ID     string `json:"ID"`
			Result *struct {
				OutputsHash string `json:"runtime_outputs_hash"`
				Payload     *struct {
					Hash string `json:"sha256"`
				} `json:"structured_payload"`
			} `json:"typed_result"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &hashed); err != nil {
		return result{}, fmt.Errorf("invalid PR source view")
	}
	outputsHash, payloadHash := map[string]string{}, map[string]string{}
	for _, task := range hashed.Tasks {
		if task.Result != nil {
			outputsHash[task.ID] = task.Result.OutputsHash
			if task.Result.Payload != nil {
				payloadHash[task.ID] = task.Result.Payload.Hash
			}
		}
	}
	collector, err := view.unique("collect-finding-context")
	if err != nil || !collector.VerifiedOutputs || collector.Result == nil || outputsHash[collector.ID] == "" {
		return result{}, fmt.Errorf("finish source selection has no receipt-verified context collection")
	}
	var count int
	if json.Unmarshal(collector.Result.Outputs["finding_count"], &count) != nil || count < 0 {
		return result{}, fmt.Errorf("finish source selection has no finding count")
	}
	sources := []finishSource{{TaskID: collector.ID, Hash: outputsHash[collector.ID]}}
	if count > 0 {
		for _, source := range view.Tasks {
			if source.ContractID != "verify-findings" {
				continue
			}
			if source.Result == nil || source.Result.Payload == nil || payloadHash[source.ID] == "" {
				return result{}, fmt.Errorf("finding verification task %s has no accepted result", source.ID)
			}
			sources = append(sources, finishSource{TaskID: source.ID, Hash: payloadHash[source.ID]})
		}
	}
	ids := make([]string, 0, len(sources))
	for _, source := range sources {
		ids = append(ids, source.TaskID)
	}
	// The selection must satisfy the same completeness checks as the finish
	// action, so a missing, repeated or foreign batch is reported here.
	if _, err := completeFindingReview(view, reviewSource{EvidenceFrom: ids}, scope, discovery); err != nil {
		return result{}, fmt.Errorf("selecting finish sources: %w", err)
	}
	return result{Outputs: map[string]any{"finish_sources": map[string]any{
		"passed": true, "source_task_ids": ids, "sources": sources,
	}}}, nil
}
