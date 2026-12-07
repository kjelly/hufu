package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
)

type handoffSource struct {
	TaskID           string   `json:"task_id"`
	ContractID       string   `json:"contract_id"`
	PayloadHash      string   `json:"payload_sha256"`
	FindingCount     int      `json:"finding_count"`
	GapCount         int      `json:"gap_count"`
	RequiresCritique bool     `json:"requires_critique"`
	WorksetKey       string   `json:"workset_key"`
	Lens             string   `json:"lens"`
	ArtifactsRead    []string `json:"artifacts_read"`
}

type gapRef struct {
	TaskID string `json:"source_task_id"`
	Index  int    `json:"gap_index"`
}

const reviewHandoffBatchSize = 32

type handoffBatch struct {
	SourceTaskIDs         []string          `json:"source_task_ids"`
	RequiredCriticSources []string          `json:"required_critic_source_task_ids"`
	Hashes                map[string]string `json:"source_hashes"`
}

type handoffInventory struct {
	SnapshotStatus        map[string]any  `json:"snapshot_status,omitempty"`
	Passed                bool            `json:"passed"`
	SourceTaskIDs         []string        `json:"source_task_ids"`
	RequiredCriticSources []string        `json:"required_critic_source_task_ids"`
	Sources               []handoffSource `json:"sources"`
	RequiredGapRefs       []gapRef        `json:"required_gap_refs"`
	Batches               []handoffBatch  `json:"batches,omitempty"`
}

// Source identity comes from the admitted contract and validated record, never
// from the agent's name: a critic can itself produce a documentation review.
func collectReviewHandoffs(current sourceSession) (handoffInventory, error) {
	inventory := handoffInventory{Passed: true, SourceTaskIDs: []string{}, RequiredCriticSources: []string{}, Sources: []handoffSource{}, RequiredGapRefs: []gapRef{}}
	seen := make(map[string]bool)
	for _, item := range current.Tasks {
		switch item.ContractID {
		case "review-primary-workset", "review-documentation-workset", "review-documentation-escalation", "review-supplement-workset":
		default:
			continue
		}
		if item.ID == "" || seen[item.ID] {
			return handoffInventory{}, fmt.Errorf("duplicate or empty review source ID")
		}
		seen[item.ID] = true
		value, err := accepted(item)
		if err != nil {
			return handoffInventory{}, err
		}
		var r record
		if err := json.Unmarshal(value.Record, &r); err != nil {
			return handoffInventory{}, err
		}
		if err := verifyReview(item, r); err != nil {
			return handoffInventory{}, err
		}
		requiresCritique := false
		for _, f := range r.Findings {
			requiresCritique = requiresCritique || findingRequiresCritique(f)
		}
		inventory.Sources = append(inventory.Sources, handoffSource{
			TaskID: item.ID, ContractID: item.ContractID, PayloadHash: item.Result.Payload.Hash,
			FindingCount: len(r.Findings), GapCount: len(r.Gaps), RequiresCritique: requiresCritique,
			WorksetKey: r.Key, Lens: r.Lens, ArtifactsRead: readReferences(item),
		})
	}
	if len(inventory.Sources) == 0 {
		return handoffInventory{}, fmt.Errorf("accepted review sources missing")
	}
	// The embedded Go action interpreter does not export generic SortFunc.
	sort.Slice(inventory.Sources, func(i, j int) bool {
		a, b := inventory.Sources[i], inventory.Sources[j]
		left, leftErr := strconv.ParseUint(a.TaskID, 10, 64)
		right, rightErr := strconv.ParseUint(b.TaskID, 10, 64)
		if leftErr == nil && rightErr == nil {
			return left < right
		}
		return a.TaskID < b.TaskID
	})
	for _, source := range inventory.Sources {
		inventory.SourceTaskIDs = append(inventory.SourceTaskIDs, source.TaskID)
		// Yaegi cannot interpret Go's range-over-integer form.
		for index := 0; index < source.GapCount; index++ {
			inventory.RequiredGapRefs = append(inventory.RequiredGapRefs, gapRef{TaskID: source.TaskID, Index: index})
		}
		if source.RequiresCritique {
			inventory.RequiredCriticSources = append(inventory.RequiredCriticSources, source.TaskID)
		}
	}
	if len(inventory.Sources) > current.handoffBatchSize() {
		batches, err := batchReviewHandoffs(current, inventory.Sources)
		if err != nil {
			return handoffInventory{}, err
		}
		inventory.Batches = batches
	}
	coverage, err := collectSnapshotCoverage(current)
	if err != nil {
		return handoffInventory{}, err
	}
	if coverage.Mode == "repository_snapshot" {
		inventory.SnapshotStatus = map[string]any{"snapshot_id": coverage.SnapshotID, "expected": len(coverage.Expected), "completed": len(coverage.Completed), "excluded": len(coverage.Excluded), "uncompleted": len(coverage.Uncompleted), "batch": coverage.Batch, "batch_count": coverage.BatchCount}
	}
	return inventory, nil
}

// A supplement and the review whose gap it addresses travel together. Their
// verified bindings define membership independently of task completion order.
func batchReviewHandoffs(current sourceSession, sources []handoffSource) ([]handoffBatch, error) {
	batchSize := current.handoffBatchSize()
	originals := make(map[string]bool)
	supplementOrigins := make(map[string]string)
	for _, item := range current.Tasks {
		if item.ContractID == "review-supplement-workset" && item.Binding != nil {
			supplementOrigins[item.ID] = item.Binding.Bindings["source_task_id"]
		}
	}
	for _, source := range sources {
		if source.ContractID != "review-supplement-workset" {
			originals[source.TaskID] = true
		}
	}
	supplements := make(map[string][]handoffSource)
	for _, source := range sources {
		if source.ContractID != "review-supplement-workset" {
			continue
		}
		origin := supplementOrigins[source.TaskID]
		if !originals[origin] {
			return nil, fmt.Errorf("supplement %s has no accepted original review", source.TaskID)
		}
		supplements[origin] = append(supplements[origin], source)
	}
	var batches []handoffBatch
	batch := newHandoffBatch()
	for _, source := range sources {
		if !originals[source.TaskID] {
			continue
		}
		extra := supplements[source.TaskID]
		if len(extra)+1 > batchSize {
			return nil, fmt.Errorf("review %s and its supplements exceed a handoff batch", source.TaskID)
		}
		if len(batch.SourceTaskIDs)+1+len(extra) > batchSize {
			batches = append(batches, batch)
			batch = newHandoffBatch()
		}
		batch.add(source)
		for _, supplement := range extra {
			batch.add(supplement)
		}
	}
	if len(batch.SourceTaskIDs) != 0 {
		batches = append(batches, batch)
	}
	return batches, nil
}

func newHandoffBatch() handoffBatch {
	return handoffBatch{SourceTaskIDs: []string{}, RequiredCriticSources: []string{}, Hashes: make(map[string]string)}
}

func handoffInventoryReceipt(inventory handoffInventory) (any, error) {
	if len(inventory.Batches) == 0 {
		return inventory, nil
	}
	data, err := json.Marshal(inventory)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	groups := make(map[string]handoffBatch, len(inventory.Batches))
	for index, batch := range inventory.Batches {
		groups[fmt.Sprintf("%02d", index+1)] = batch
	}
	return map[string]any{"passed": true, "groups": groups, "inventory_sha256": hex.EncodeToString(digest[:])}, nil
}

func (batch *handoffBatch) add(source handoffSource) {
	batch.SourceTaskIDs = append(batch.SourceTaskIDs, source.TaskID)
	batch.Hashes[source.TaskID] = source.PayloadHash
	if source.RequiresCritique {
		batch.RequiredCriticSources = append(batch.RequiredCriticSources, source.TaskID)
	}
}

func findingRequiresCritique(f finding) bool {
	return f.RequiresCritique || f.Severity == "warning" || f.Severity == "error"
}

func readReferences(item sourceTask) []string {
	refs := []string{}
	for _, file := range item.Result.FilesRead {
		refs = append(refs, file.Path)
	}
	sort.Strings(refs)
	return refs
}

func verifyHandoffInventory(current sourceSession) error {
	expected, err := collectReviewHandoffs(current)
	if err != nil {
		return err
	}
	receipt, err := handoffInventoryReceipt(expected)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	found := false
	for _, item := range current.Tasks {
		if item.ContractID != "inventory-review-handoffs" {
			continue
		}
		if found || !item.VerifiedOutputs || item.Result == nil || !equalJSON(encoded, item.Result.RuntimeOutputs["review_handoff_inventory"]) {
			return fmt.Errorf("missing, stale, or ambiguous review handoff inventory")
		}
		found = true
	}
	if !found {
		return fmt.Errorf("review handoff inventory missing")
	}
	return nil
}
