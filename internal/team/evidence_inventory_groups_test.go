package team

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestContractDataflowGroupedInventoryKeepsAcceptedSourcesBound(t *testing.T) {
	c := newTestCoordinator(t)
	compiled := compileFixtureJSONSchema(t, "fixture.json", `{"type":"object","properties":{"ready":{"const":true}},"required":["ready"]}`)
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	ref := compiled.ref(true)
	payload, err := validateStructuredResultPayload(compiled, ref, []byte(`{"ready":true}`))
	if err != nil {
		t.Fatal(err)
	}
	newAccepted := func(id string) *TodoItem {
		return &TodoItem{
			ID: id, Agent: "reader", Status: TaskDone, ResultContract: &ref,
			TypedResult: &TaskResult{TaskID: id, Agent: "reader", Attempt: 1, Status: TaskResultStatusSuccess, Summary: "verified fixture", StructuredPayload: payload},
		}
	}
	var tasks []*TodoItem
	var all []string
	groups := make(map[string]any)
	for group := range 3 {
		var ids []string
		hashes := make(map[string]string)
		for offset := range 24 {
			id := fmt.Sprint(1 + 24*group + offset)
			task := newAccepted(id)
			tasks = append(tasks, task)
			all = append(all, id)
			ids = append(ids, id)
			hashes[id] = payload.SHA256
		}
		groups[fmt.Sprintf("group-%d", group)] = map[string]any{"all": ids, "required": []string{ids[0]}, "hashes": hashes}
	}
	c.taskTracker.TodoList().Restore(tasks)
	inventory := seedReviewEvidenceInventory(t, c, all, []string{})
	setPlan := func(plan map[string]any) {
		t.Helper()
		normalized, err := inventoryFixtureJSON(map[string]any{"plan": map[string]any{"groups": plan}})
		if err != nil {
			t.Fatal(err)
		}
		outputs, digest, err := CanonicalizeRuntimeOutputs(normalized)
		if err != nil {
			t.Fatal(err)
		}
		inventory.TypedResult.RuntimeOutputs, inventory.TypedResult.RuntimeOutputsHash = outputs, digest
		inventory.ExecutionReceipt.RuntimeOutputsHash = digest
		items := c.taskTracker.TodoList().Items()
		*todoItemByID(items, inventory.ID) = *inventory
		c.taskTracker.TodoList().Restore(items)
		c.storeSubmittedTaskResult(inventory.ID, inventory.TypedResult)
	}
	setPlan(groups)
	expansion := EvidenceInventorySpec{
		TaskID: inventory.ContractID, Output: "plan", GroupsPointer: "/groups", IDsPointer: "/required",
		HashesPointer: "/hashes", MaxSources: 24, Goal: "Check {source_task_id}",
	}
	fanIn := expansion
	fanIn.IDsPointer, fanIn.FromFanOut, fanIn.Goal = "/all", "audit", ""
	audit := TaskDef{ID: "audit", ContractID: "audit", EvidenceInventory: new(expansion)}
	report := TaskDef{ID: "report", ContractID: "report", EvidenceInventory: new(fanIn)}
	c.session.ContractTasks = []TaskDef{audit, report}

	children, err := c.expandFanOutTasks(t.Context(), []TaskDef{audit})
	if err != nil || len(children) != 3 {
		t.Fatalf("expand %d groups: %v", len(children), err)
	}
	if _, err := c.expandFanOutTasks(t.Context(), []TaskDef{report}); err == nil {
		t.Fatal("missing accepted group critiques allowed synthesis")
	}
	snapshot := &c.sessionData.RunInputSnapshots[0]
	items := c.taskTracker.TodoList().Items()
	for index, child := range children {
		if child.EvidenceInventoryBinding.Group != fmt.Sprintf("group-%d", index) ||
			!slices.Equal(child.EvidenceFrom, []string{all[index*24]}) {
			t.Fatalf("group %d crossed evidence ownership: %+v", index, child.EvidenceInventoryBinding)
		}
		item := newAccepted(fmt.Sprintf("audit-%d", index))
		item.ContractID, item.EvidenceFrom = audit.ID, child.EvidenceFrom
		item.EvidenceInventoryBinding = child.EvidenceInventoryBinding
		attachInventoryTestReceipt(c, item, snapshot)
		items = append(items, item)
	}
	c.taskTracker.TodoList().Restore(items)
	reports, err := c.expandFanOutTasks(t.Context(), []TaskDef{report})
	if err != nil || len(reports) != 3 {
		t.Fatalf("bind %d grouped reports: %v", len(reports), err)
	}
	for index, row := range reports {
		want := append(slices.Clone(all[index*24:(index+1)*24]), fmt.Sprintf("audit-%d", index))
		if !slices.Equal(row.EvidenceFrom, want) || row.EvidenceInventoryBinding.Group != fmt.Sprintf("group-%d", index) {
			t.Fatalf("report %d has substituted sources: %v", index, row.EvidenceFrom)
		}
	}
	saved := newAccepted("report-0")
	saved.ContractID, saved.EvidenceFrom = report.ID, reports[0].EvidenceFrom
	saved.EvidenceInventoryBinding = reports[0].EvidenceInventoryBinding
	attachInventoryTestReceipt(c, saved, snapshot)
	items = append(items, saved)
	c.taskTracker.TodoList().Restore(items)
	remaining, err := c.expandFanOutTasks(t.Context(), []TaskDef{report})
	if err != nil || len(remaining) != 2 || remaining[0].EvidenceInventoryBinding.Group != "group-1" {
		t.Fatalf("accepted group did not survive redispatch: %v %v", remaining, err)
	}
	saved.EvidenceFrom = reports[1].EvidenceFrom
	if err := c.validateInventoryOccurrence(t.Context(), saved, newInventoryReplayValidation()); err == nil {
		t.Fatal("cross-group recovery evidence was accepted")
	}
	firstGroup := groups["group-0"].(map[string]any)
	firstHashes := firstGroup["hashes"].(map[string]string)
	firstHashes[all[0]] = strings.Repeat("0", 64)
	setPlan(groups)
	if _, err := c.expandFanOutTasks(t.Context(), []TaskDef{audit}); err == nil || !strings.Contains(err.Error(), "payload hash mismatch") {
		t.Fatalf("substituted group hash was accepted: %v", err)
	}
	firstHashes[all[0]] = payload.SHA256
	groups["group-1"] = groups["group-0"]
	setPlan(groups)
	if _, err := c.expandFanOutTasks(t.Context(), []TaskDef{audit}); err == nil || !strings.Contains(err.Error(), "belongs to both") {
		t.Fatalf("duplicated group plan was accepted: %v", err)
	}
}
