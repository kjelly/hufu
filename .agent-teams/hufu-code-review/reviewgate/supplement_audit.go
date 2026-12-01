package main

import (
	"encoding/json"
	"fmt"
	"strconv"
)

const maxSupplementSourceReviews = 2000

type supplementOutcome struct {
	SourceTaskID string             `json:"source_task_id"`
	GapIndex     int                `json:"gap_index"`
	Kind         string             `json:"kind"`
	WorksetKey   string             `json:"workset_key"`
	Limitations  []sourceLimitation `json:"limitations"`
}

func acceptedSupplementAction(item sourceTask) error {
	if !item.VerifiedOutputs {
		return fmt.Errorf("supplement action lacks verified runtime outputs: %s", item.OutputsError)
	}
	return nil
}

func collectSupplementOutcomes(current sourceSession) ([]supplementOutcome, error) {
	outcomes := []supplementOutcome{}
	requests, err := collectSupplementRequests(current)
	if err != nil {
		return nil, err
	}
	var inventory, producer *sourceTask
	for index := range current.Tasks {
		item := &current.Tasks[index]
		switch item.ContractID {
		case "inventory-review-supplement-requests":
			if inventory != nil {
				return nil, fmt.Errorf("supplement request inventory exceeded its single round")
			}
			inventory = item
		case "prepare-review-supplement":
			if producer != nil {
				return nil, fmt.Errorf("supplement preparation exceeded its single round")
			}
			producer = item
		}
	}
	if len(requests.Requests) == 0 && inventory == nil && producer == nil {
		for _, item := range current.Tasks {
			if item.ContractID == "review-supplement-workset" {
				return nil, fmt.Errorf("supplement review has no accepted producer")
			}
		}
		return outcomes, nil
	}
	if inventory == nil || producer == nil {
		return nil, fmt.Errorf("typed source gaps require the bounded supplement request and prepare actions before report inventory")
	}
	if err := acceptedSupplementAction(*inventory); err != nil {
		return nil, err
	}
	if err := acceptedSupplementAction(*producer); err != nil {
		return nil, err
	}
	if err := verifySupplementRequests(current.ArtifactDataDirectory, inventory.Result.RuntimeOutputs["review_supplement_requests"], requests); err != nil {
		return nil, err
	}
	var round int
	var prepared bool
	if json.Unmarshal(producer.Result.RuntimeOutputs["supplement_round"], &round) != nil || round != 1 || json.Unmarshal(producer.Result.RuntimeOutputs["supplement_prepared"], &prepared) != nil || !prepared {
		return nil, fmt.Errorf("supplement producer lacks its single-round attestation")
	}
	outcomes, err = loadSupplementOutcomes(current.ArtifactDataDirectory, producer.Result.RuntimeOutputs)
	if err != nil {
		return nil, err
	}
	if outcomes == nil || len(outcomes) != len(requests.Requests) {
		return nil, fmt.Errorf("supplement outcomes omit accepted requests")
	}
	byKey := map[string]frozenGapIdentity{}
	for index, outcome := range outcomes {
		request := requests.Requests[index]
		if outcome.SourceTaskID != request.SourceTaskID || outcome.GapIndex != request.GapIndex || outcome.Kind != request.Kind || outcome.Limitations == nil {
			return nil, fmt.Errorf("supplement outcome changed an original gap identity")
		}
		if outcome.WorksetKey == "" {
			if len(outcome.Limitations) == 0 {
				return nil, fmt.Errorf("unmaterialized supplement lacks typed limitations")
			}
			continue
		}
		if _, duplicate := byKey[outcome.WorksetKey]; duplicate {
			return nil, fmt.Errorf("duplicate supplemental workset identity")
		}
		byKey[outcome.WorksetKey] = frozenGapIdentity{TaskID: request.SourceTaskID, Index: request.GapIndex, Hash: request.SourceHash}
	}
	originals := 0
	for _, item := range current.Tasks {
		switch item.ContractID {
		case "review-primary-workset", "review-documentation-workset", "review-documentation-escalation":
			originals++
		}
	}
	if err := verifySupplementCapacity(originals, len(byKey)); err != nil {
		return nil, err
	}
	if err := verifySupplementReviews(current, byKey); err != nil {
		return nil, err
	}
	return outcomes, nil
}

func verifySupplementCapacity(originals, supplements int) error {
	if originals+supplements > maxSupplementSourceReviews {
		return fmt.Errorf("supplement exceeds the %d-review source bound", maxSupplementSourceReviews)
	}
	if supplements > 8 {
		return fmt.Errorf("supplement workset exceeds eight-item round limit")
	}
	return nil
}

func verifySupplementRequests(directory string, issued json.RawMessage, requests supplementRequests) error {
	var receipt struct {
		Round      int                          `json:"round"`
		SnapshotID string                       `json:"run_input_snapshot_id"`
		Count      int                          `json:"request_count"`
		Artifact   *snapshotInventoryReference  `json:"artifact"`
		Pages      []snapshotInventoryReference `json:"pages"`
	}
	if err := json.Unmarshal(issued, &receipt); err != nil {
		return err
	}
	if receipt.Artifact == nil && receipt.Pages == nil {
		expected, err := json.Marshal(requests)
		if err != nil || !equalJSON(expected, issued) {
			return fmt.Errorf("supplement requests differ from the accepted original gaps")
		}
		return nil
	}
	if receipt.Round != requests.Round || receipt.SnapshotID != requests.SnapshotID || receipt.Count != len(requests.Requests) {
		return fmt.Errorf("supplement request receipt differs from the accepted original gaps")
	}
	if receipt.Artifact != nil {
		if receipt.Pages != nil {
			return fmt.Errorf("conflicting supplement request artifacts")
		}
		receipt.Pages = []snapshotInventoryReference{*receipt.Artifact}
	}
	start := 0
	for _, ref := range receipt.Pages {
		if ref.Kind != "review_supplement_requests" {
			return fmt.Errorf("invalid supplement request artifact kind")
		}
		data, err := readSnapshotArtifact(directory, ref)
		if err != nil {
			return err
		}
		var part supplementRequests
		if err := json.Unmarshal(data, &part); err != nil || len(part.Requests) == 0 || len(part.Requests) > len(requests.Requests)-start {
			return fmt.Errorf("invalid supplement request page")
		}
		end := start + len(part.Requests)
		expected := requests
		expected.Requests = requests.Requests[start:end]
		body, err := json.Marshal(expected)
		if err != nil || !equalJSON(body, data) {
			return fmt.Errorf("supplement request page differs from the accepted original gaps")
		}
		start = end
	}
	if start != len(requests.Requests) {
		return fmt.Errorf("supplement request pages omitted accepted gaps")
	}
	return nil
}

func loadSupplementOutcomes(directory string, outputs map[string]json.RawMessage) ([]supplementOutcome, error) {
	data, single, paged := outputs["supplement_outcomes"], outputs["supplement_outcomes_artifact"], outputs["supplement_outcomes_pages"]
	var outcomes []supplementOutcome
	if single == nil && paged == nil {
		err := json.Unmarshal(data, &outcomes)
		return outcomes, err
	}
	if data != nil || (single != nil && paged != nil) {
		return nil, fmt.Errorf("conflicting supplement outcome evidence")
	}
	var pages []snapshotInventoryReference
	if single != nil {
		var ref snapshotInventoryReference
		if err := json.Unmarshal(single, &ref); err != nil {
			return nil, err
		}
		pages = []snapshotInventoryReference{ref}
	} else if err := json.Unmarshal(paged, &pages); err != nil {
		return nil, err
	}
	for _, ref := range pages {
		if ref.Kind != "review_supplement_outcomes" {
			return nil, fmt.Errorf("invalid supplement outcome artifact kind")
		}
		body, err := readSnapshotArtifact(directory, ref)
		if err != nil {
			return nil, err
		}
		var part []supplementOutcome
		if err := json.Unmarshal(body, &part); err != nil || len(part) == 0 {
			return nil, fmt.Errorf("invalid supplement outcome page")
		}
		outcomes = append(outcomes, part...)
	}
	return outcomes, nil
}

type frozenGapIdentity struct {
	TaskID string
	Index  int
	Hash   string
}

func verifySupplementReviews(current sourceSession, byKey map[string]frozenGapIdentity) error {
	for _, item := range current.Tasks {
		if item.ContractID != "review-supplement-workset" {
			continue
		}
		if item.Binding == nil {
			return fmt.Errorf("supplement review lacks its frozen binding")
		}
		binding := item.Binding.Bindings
		identity, ok := byKey[binding["key"]]
		if !ok || binding["source_task_id"] != identity.TaskID || binding["source_gap_index"] != strconv.Itoa(identity.Index) || binding["source_payload_sha256"] != identity.Hash || binding["supplement_round"] != "1" {
			return fmt.Errorf("supplement review does not match its accepted request")
		}
		if _, err := accepted(item); err != nil {
			return err
		}
		delete(byKey, binding["key"])
	}
	if len(byKey) != 0 {
		return fmt.Errorf("supplement workset has not completed incremental review")
	}
	return nil
}
