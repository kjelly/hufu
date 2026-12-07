package main

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/team"
)

func TestInventoryBatchesKeepMatchingSupplementAndCritique(t *testing.T) {
	var sources []handoffSource
	for index := range 70 {
		id := strconv.Itoa(index + 1)
		sources = append(sources, handoffSource{TaskID: id, ContractID: "review-primary-workset", PayloadHash: "hash-" + id, RequiresCritique: index == 31})
	}
	sources = append(sources, handoffSource{TaskID: "71", ContractID: "review-supplement-workset", PayloadHash: "hash-71", RequiresCritique: true})
	var supplemental sourceTask
	if err := json.Unmarshal([]byte(`{"ID":"71","contract_id":"review-supplement-workset","workset_binding":{"bindings":{"source_task_id":"32"}}}`), &supplemental); err != nil {
		t.Fatal(err)
	}
	batches, err := batchReviewHandoffs(sourceSession{Tasks: []sourceTask{supplemental}}, sources)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 3 || len(batches[0].SourceTaskIDs) != 31 ||
		!slices.Equal(batches[1].SourceTaskIDs[:2], []string{"32", "71"}) ||
		!slices.Equal(batches[1].RequiredCriticSources, []string{"32", "71"}) {
		t.Fatalf("unexpected review and supplement membership: %v", batches)
	}
	hashes := make(map[string]string)
	for _, batch := range batches {
		if len(batch.SourceTaskIDs) > reviewHandoffBatchSize || len(batch.SourceTaskIDs) != len(batch.Hashes) {
			t.Fatalf("unbounded or inconsistent handoff batch: %v", batch)
		}
		for _, id := range batch.SourceTaskIDs {
			if hashes[id] != "" || batch.Hashes[id] == "" {
				t.Fatalf("duplicated or substituted review source %q", id)
			}
			hashes[id] = batch.Hashes[id]
		}
	}
	for _, source := range sources {
		if hashes[source.TaskID] != source.PayloadHash {
			t.Fatalf("missing bound source %s", source.TaskID)
		}
	}
	if _, err := batchReviewHandoffs(sourceSession{}, sources); err == nil {
		t.Fatal("supplement with no verified origin was assigned")
	}
}

func TestGroupedInventoryFitsTheNativeOutputLimit(t *testing.T) {
	inventory := handoffInventory{Passed: true}
	for index := range 2000 {
		inventory.Sources = append(inventory.Sources, handoffSource{
			TaskID: strconv.Itoa(index + 1), ContractID: "review-primary-workset",
			PayloadHash: strings.Repeat("f", 64), RequiresCritique: true, GapCount: 1,
		})
	}
	var err error
	inventory.Batches, err = batchReviewHandoffs(sourceSession{}, inventory.Sources)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := handoffInventoryReceipt(inventory)
	if err != nil {
		t.Fatal(err)
	}
	data := raw(t, map[string]any{"review_handoff_inventory": receipt, "review_handoff_batch_count": len(inventory.Batches)})
	var outputs map[string]any
	if err := json.Unmarshal(data, &outputs); err != nil {
		t.Fatal(err)
	}
	if _, _, err := team.CanonicalizeRuntimeOutputs(outputs); err != nil {
		t.Fatalf("the full bounded handoff cannot cross the native output contract: %v", err)
	}
}

func TestInventoryIncludesDocumentationReviewPerformedByCritic(t *testing.T) {
	fixture := gateFixture(t)
	doc := record{Kind: "review", Revision: "frozen-head", Key: "unit-0000", Lens: "documentation-risk", Findings: []finding{
		{Summary: "Undefined recovery status", Detail: "Machine consumers cannot interpret it", Severity: "warning", RequiresCritique: true, Evidence: []string{"snapshot-a"}},
	}, Gaps: []json.RawMessage{}}
	item := fixtureTask(t, "13", "review-documentation-escalation", "success", payload{Record: raw(t, doc)}, doc, nil)
	// Real checkpoints identify this worker as critic. It is still a review.
	encoded := raw(t, map[string]any{"Agent": "critic"})
	if err := json.Unmarshal(encoded, &item); err != nil {
		t.Fatal(err)
	}
	fixture.Tasks = append(fixture.Tasks, item)
	inventory, err := fixtureCollectReviewHandoffs(fixture, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inventory.SourceTaskIDs, []string{"3", "4", "13"}) || !slices.Equal(inventory.RequiredCriticSources, []string{"3", "4", "13"}) {
		t.Fatalf("documentation critic was omitted: %+v", inventory)
	}
	if inventory.Sources[2].PayloadHash != item.Result.Payload.Hash || inventory.Sources[2].FindingCount != 1 {
		t.Fatalf("source identity not preserved: %+v", inventory.Sources[2])
	}
	if inventory.Sources[2].TaskID != "13" || inventory.Sources[2].WorksetKey != "unit-0000" || inventory.Sources[2].Lens != "documentation-risk" || !slices.Equal(inventory.Sources[2].ArtifactsRead, []string{"snapshot-a", "snapshot-b"}) {
		t.Fatalf("task/workset/artifact ownership lost: %+v", inventory.Sources[2])
	}
	if _, _, err := fixtureVerify(fixture, "run-1"); err == nil || !strings.Contains(err.Error(), "unassigned required critique") {
		t.Fatalf("missing independent documentation critique accepted: %v", err)
	}
}

func TestInventoryRejectsUnacceptedOrSubstitutedHandoffs(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*session)
	}{
		{"pending", func(s *session) { s.Tasks[0].Status = "in_progress" }},
		{"stale_run", func(s *session) { s.Tasks[0].Receipt.RunID = "old-run" }},
		{"payload_hash", func(s *session) { s.Tasks[0].Result.Payload.Hash = strings.Repeat("0", 64) }},
		{"item_identity", func(s *session) { s.Tasks[0].Binding.Bindings["key"] = "other-item" }},
		{"duplicate", func(s *session) { s.Tasks = append(s.Tasks, s.Tasks[0]) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := gateFixture(t)
			test.edit(&fixture)
			if _, err := fixtureCollectReviewHandoffs(fixture, "run-1"); err == nil {
				t.Fatal("invalid review handoff accepted")
			}
		})
	}
}

func TestInventoryVerificationRejectsOmittedSource(t *testing.T) {
	fixture := gateFixture(t)
	var inventory handoffInventory
	if err := json.Unmarshal(fixture.Tasks[7].Result.RuntimeOutputs["review_handoff_inventory"], &inventory); err != nil {
		t.Fatal(err)
	}
	inventory.RequiredCriticSources = inventory.RequiredCriticSources[:1]
	fixture.Tasks[7].Result.RuntimeOutputs["review_handoff_inventory"] = raw(t, inventory)
	if err := fixtureVerifyHandoffInventory(fixture, "run-1"); err == nil {
		t.Fatal("inventory omitted a required source")
	}
}

func TestInventoryEnumeratesOriginalGapIndices(t *testing.T) {
	fixture := gateFixture(t)
	for _, source := range []struct {
		id, contract string
		gapCount     int
	}{
		{"13", "review-documentation-escalation", 2},
		{"10", "review-primary-workset", 4},
	} {
		r := record{Kind: "review", Revision: "frozen-head", Key: "unit-" + source.id, Lens: "general"}
		for index := range source.gapCount {
			r.Gaps = append(r.Gaps, raw(t, map[string]any{"description": "Local limitation", "missing_evidence": "caller", "index": index}))
		}
		fixture.Tasks = append(fixture.Tasks, fixtureTask(t, source.id, source.contract, "completed_with_gaps", payload{Record: raw(t, r)}, r, nil))
	}
	inventory, err := fixtureCollectReviewHandoffs(fixture, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []gapRef{{"3", 0}, {"10", 0}, {"10", 1}, {"10", 2}, {"10", 3}, {"13", 0}, {"13", 1}}
	if !slices.Equal(inventory.RequiredGapRefs, want) {
		t.Fatalf("gap refs = %v, want %v; nested critic records must not add gaps", inventory.RequiredGapRefs, want)
	}
	for index, count := range []int{1, 0, 4, 2} {
		if inventory.Sources[index].GapCount != count {
			t.Fatalf("source %s gap count = %d, want %d", inventory.Sources[index].TaskID, inventory.Sources[index].GapCount, count)
		}
	}
}

func TestInventoryVerificationRejectsInventedGapIndex(t *testing.T) {
	fixture := gateFixture(t)
	var inventory handoffInventory
	if err := json.Unmarshal(fixture.Tasks[7].Result.RuntimeOutputs["review_handoff_inventory"], &inventory); err != nil {
		t.Fatal(err)
	}
	inventory.RequiredGapRefs = append(inventory.RequiredGapRefs, gapRef{TaskID: "3", Index: 1})
	fixture.Tasks[7].Result.RuntimeOutputs["review_handoff_inventory"] = raw(t, inventory)
	if err := fixtureVerifyHandoffInventory(fixture, "run-1"); err == nil {
		t.Fatal("inventory with an invented gap accepted")
	}
}

func TestEmbeddedInventoryActionUsesCurrentCheckpoint(t *testing.T) {
	teamDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := team.LoadTeam(teamDir, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	provider, ok := loaded.ProviderRegistry.Get("inventory-review-handoffs")
	if !ok {
		t.Fatal("inventory provider is not registered")
	}
	workspace, _ := actionFixture(t)
	root, _, err := checkpointRoot(workspace, "run-1", "action-1")
	if err != nil {
		t.Fatal(err)
	}
	data := readCheckpoint(t, root)
	var current session
	if err := json.Unmarshal(data, &current); err != nil {
		t.Fatal(err)
	}
	current.Tasks[len(current.Tasks)-1].ContractID = "inventory-review-handoffs"
	current.Tasks[0].Binding.Bindings["reference_candidate_ids"] = `["ref-000000","ref-000001","ref-000002"]`
	replacePayload(t, &current.Tasks[0], func(p *payload) {
		var r record
		if err := json.Unmarshal(p.Record, &r); err != nil {
			t.Fatal(err)
		}
		r.References = []referenceAssessment{
			{ID: "ref-000000", Kind: "required", Rationale: "Current instruction requires this target", Evidence: []string{"snapshot-a"}, FindingIndex: new(0)},
			{ID: "ref-000001", Kind: "uncertain", Rationale: "Context is incomplete", Evidence: []string{"snapshot-a"}, GapIndex: new(0)},
			{ID: "ref-000002", Kind: "deleted", Rationale: "Scratch cleanup record", Evidence: []string{"snapshot-a"}},
		}
		p.Record = raw(t, r)
	})
	writeCheckpoint(t, root, raw(t, current))
	ctx := team.WithActionEnvironment(t.Context(), team.ActionEnvironment{Workspace: workspace, RunID: "run-1", ActionInvocationID: "action-1", TaskID: "8"})
	result, err := provider.Execute(ctx, team.Action{Capability: "inventory-review-handoffs", Type: "inventory_review_handoffs", Payload: `{"scope":{"kind":"last_n","count":10,"history":"first_parent","head":"HEAD"}}`})
	if err != nil {
		t.Fatalf("configured embedded inventory: %v", err)
	}
	var envelope struct {
		Outputs map[string]json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(raw(t, result), &envelope); err != nil {
		t.Fatal(err)
	}
	var inventory handoffInventory
	if err := json.Unmarshal(envelope.Outputs["review_handoff_inventory"], &inventory); err != nil {
		t.Fatal(err)
	}
	if !inventory.Passed || !slices.Equal(inventory.RequiredCriticSources, []string{"3", "4"}) {
		t.Fatalf("incorrect native inventory: %+v", inventory)
	}
	if !slices.Equal(inventory.RequiredGapRefs, []gapRef{{"3", 0}}) || inventory.Sources[0].GapCount != 1 || inventory.Sources[1].GapCount != 0 {
		t.Fatalf("native inventory changed the gap universe: %+v", inventory)
	}
	current.Tasks[0].Binding.Bindings["reference_candidate_ids"] = `["ref-000000","ref-000001","ref-000003"]`
	writeCheckpoint(t, root, raw(t, current))
	if _, err := provider.Execute(ctx, team.Action{Capability: "inventory-review-handoffs", Type: "inventory_review_handoffs", Payload: `{"scope":{"kind":"last_n","count":10,"history":"first_parent","head":"HEAD"}}`}); err == nil || !strings.Contains(err.Error(), "substituted") {
		t.Fatalf("embedded inventory accepted substituted reference classification: %v", err)
	}
}

func TestReviewGateBatchSizeOverrideAndValidation(t *testing.T) {
	if got := (sourceSession{}).handoffBatchSize(); got != reviewHandoffBatchSize {
		t.Fatalf("default handoffBatchSize = %d, want %d", got, reviewHandoffBatchSize)
	}
	teamDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := team.LoadTeam(teamDir, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	provider, ok := loaded.ProviderRegistry.Get("inventory-review-handoffs")
	if !ok {
		t.Fatal("inventory provider is not registered")
	}
	workspace, _ := actionFixture(t)
	root, _, err := checkpointRoot(workspace, "run-1", "action-1")
	if err != nil {
		t.Fatal(err)
	}
	var current session
	if err := json.Unmarshal(readCheckpoint(t, root), &current); err != nil {
		t.Fatal(err)
	}
	current.Tasks[len(current.Tasks)-1].ContractID = "inventory-review-handoffs"
	writeCheckpoint(t, root, raw(t, current))
	ctx := team.WithActionEnvironment(t.Context(), team.ActionEnvironment{Workspace: workspace, RunID: "run-1", ActionInvocationID: "action-1", TaskID: "8"})

	result, err := provider.Execute(ctx, team.Action{Capability: "inventory-review-handoffs", Type: "inventory_review_handoffs", Payload: `{"scope":{"kind":"last_n","count":10,"history":"first_parent","head":"HEAD"},"max_batch_size":1}`})
	if err != nil {
		t.Fatalf("bounded max_batch_size=1 failed: %v", err)
	}
	var envelope struct {
		Outputs map[string]json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(raw(t, result), &envelope); err != nil {
		t.Fatal(err)
	}
	var batchCount int
	if err := json.Unmarshal(envelope.Outputs["review_handoff_batch_count"], &batchCount); err != nil || batchCount != 2 {
		t.Fatalf("max_batch_size=1 produced %d batches, want 2 (%v)", batchCount, err)
	}

	for _, invalid := range []string{"0", "-1", "33"} {
		payload := `{"scope":{"kind":"last_n","count":10,"history":"first_parent","head":"HEAD"},"max_batch_size":` + invalid + `}`
		if _, err := provider.Execute(ctx, team.Action{Capability: "inventory-review-handoffs", Type: "inventory_review_handoffs", Payload: payload}); err == nil {
			t.Fatalf("invalid max_batch_size=%s was accepted", invalid)
		}
	}
}
