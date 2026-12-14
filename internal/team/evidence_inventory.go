package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// EvidenceInventorySpec selects accepted task IDs and their payload hashes
// from a receipt-verified action output. A fan-in names the expansion whose
// accepted children it must also consume.
type EvidenceInventorySpec struct {
	TaskID        string `json:"task_id" yaml:"task-id"`
	Output        string `json:"output" yaml:"output"`
	IDsPointer    string `json:"ids_pointer" yaml:"ids-pointer"`
	HashesPointer string `json:"hashes_pointer" yaml:"hashes-pointer"`
	MaxSources    int    `json:"max_sources" yaml:"max-sources"`
	GroupsPointer string `json:"groups_pointer,omitempty" yaml:"groups-pointer,omitempty"`
	FromFanOut    string `json:"from_fan_out,omitempty" yaml:"from-fan-out,omitempty"`
	// Direct makes the ids-pointer list the complete evidence_from of a single
	// task. A source that is a native action is pinned by its runtime outputs
	// hash instead of a model payload hash.
	Direct bool   `json:"direct,omitempty" yaml:"direct,omitempty"`
	Goal   string `json:"goal,omitempty" yaml:"goal,omitempty"`
	// Contracts binds evidence_from to the accepted tasks of these static
	// contracts of the same run; no inventory action is involved.
	Contracts []string `json:"contracts,omitempty" yaml:"contracts,omitempty"`
}

func (s *EvidenceInventorySpec) isExpansion() bool {
	return s != nil && s.FromFanOut == "" && !s.Direct && len(s.Contracts) == 0
}

func (s *EvidenceInventorySpec) isGrouped() bool { return s != nil && s.GroupsPointer != "" }

// The child occurrence owns the binding and its runtime ID. The complete
// native receipt remains on the inventory occurrence.
type EvidenceInventoryBinding struct {
	InventoryTaskID string `json:"inventory_task_id"`
	InvocationID    string `json:"action_invocation_id"`
	OutputsHash     string `json:"runtime_outputs_hash"`
	Group           string `json:"group,omitempty"`
	SourceTaskID    string `json:"source_task_id,omitempty"`
	SourceHash      string `json:"source_payload_sha256,omitempty"`
}

func (b *EvidenceInventoryBinding) clone() *EvidenceInventoryBinding {
	if b == nil {
		return nil
	}
	return new(*b)
}

func isExpandedInventoryTask(task TaskDef) bool {
	return task.EvidenceInventory.isExpansion() && task.EvidenceInventoryBinding != nil && task.EvidenceInventoryBinding.SourceTaskID != ""
}

func validateEvidenceInventoryContracts(session *TeamSession, declared map[string]TaskDef) error {
	for _, task := range session.ContractTasks {
		spec := task.EvidenceInventory
		if spec == nil {
			continue
		}
		if spec.fromContracts() {
			if err := validateContractSources(session, declared, task, spec); err != nil {
				return err
			}
			continue
		}
		if !session.Config.Delegation.BindTaskGoalContracts || task.FanOut != nil || (task.Action != nil && !spec.Direct) ||
			(spec.isExpansion() && (!task.Optional || !strings.Contains(spec.Goal, "{source_task_id}") ||
				len(task.DependsOnContracts) > 0 || task.OnFailureContract != "")) ||
			(spec.Direct && (spec.FromFanOut != "" || spec.GroupsPointer != "" || spec.Goal != "")) ||
			(spec.isGrouped() && (!task.Optional || len(task.DependsOnContracts) > 0 || task.OnFailureContract != "")) {
			return fmt.Errorf("contract %q has incompatible evidence-inventory configuration", task.ID)
		}
		source := declared[contractEdgeKey(spec.TaskID)]
		if source.Action == nil || source.ID == task.ID || strings.TrimSpace(spec.Output) == "" ||
			spec.MaxSources < 1 || spec.MaxSources > maxConfiguredEvidenceSources ||
			spec.IDsPointer == "" || spec.HashesPointer == "" ||
			validateJSONPointer(spec.IDsPointer) != nil || validateJSONPointer(spec.HashesPointer) != nil ||
			(spec.isGrouped() && validateJSONPointer(spec.GroupsPointer) != nil) {
			return fmt.Errorf("contract %q requires a native inventory task, output, valid pointers and bounded max-sources", task.ID)
		}
		if !spec.isExpansion() && !spec.Direct {
			fanOut := declared[contractEdgeKey(spec.FromFanOut)].EvidenceInventory
			if !fanOut.isExpansion() || fanOut.TaskID != spec.TaskID || fanOut.Output != spec.Output ||
				fanOut.HashesPointer != spec.HashesPointer || fanOut.GroupsPointer != spec.GroupsPointer {
				return fmt.Errorf("contract %q must name an expansion of the same evidence inventory", task.ID)
			}
		}
	}
	return nil
}

type acceptedInventory struct {
	receipt EvidenceInventoryBinding
	ids     []string
	hashes  map[string]string
	origins map[string]string
}

func (c *Coordinator) loadAcceptedInventory(ctx context.Context, spec *EvidenceInventorySpec) (acceptedInventory, error) {
	inventories, err := c.loadAcceptedInventories(ctx, spec)
	if err != nil {
		return acceptedInventory{}, err
	}
	if len(inventories) != 1 || inventories[0].receipt.Group != "" {
		return acceptedInventory{}, fmt.Errorf("grouped evidence inventory requires an occurrence group")
	}
	return inventories[0], nil
}

func (c *Coordinator) loadAcceptedInventories(ctx context.Context, spec *EvidenceInventorySpec) ([]acceptedInventory, error) {
	if spec == nil {
		return nil, fmt.Errorf("missing frozen evidence inventory declaration")
	}
	progress := c.beginRuntimeValidation("inventory_sources", "")
	defer progress.close()
	ref := FactRef{Name: "evidence inventory", TaskID: spec.TaskID, RuntimeOutput: spec.Output}
	value, source, receipt, err := c.resolveVerifiedRuntimeOutput(ctx, ref, spec.Output)
	if err != nil {
		return nil, err
	}
	common := acceptedInventory{
		receipt: EvidenceInventoryBinding{
			InventoryTaskID: source.ID, InvocationID: receipt.ActionInvocationID, OutputsHash: receipt.RuntimeOutputsHash,
		},
	}
	common.origins, err = c.recoveredTaskOutputOrigins(ctx, c.taskTracker.TodoList().Items())
	if err != nil {
		return nil, err
	}
	if !spec.isGrouped() {
		inventory, err := c.bindAcceptedInventory(ctx, spec, common, value, progress)
		return []acceptedInventory{inventory}, err
	}
	rawGroups, err := resolveJSONPointer(value, spec.GroupsPointer)
	if err != nil {
		return nil, fmt.Errorf("inventory groups: %w", err)
	}
	groups, ok := rawGroups.(map[string]any)
	if !ok || len(groups) == 0 || len(groups) > maxConfiguredEvidenceSources {
		return nil, fmt.Errorf("inventory %s must contain a bounded object of groups", spec.GroupsPointer)
	}
	inventories := make([]acceptedInventory, 0, len(groups))
	seen := make(map[string]string)
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		if key == "" || strings.TrimSpace(key) != key || strings.ContainsAny(key, "\x00\r\n") || len(key) > 64 {
			return nil, fmt.Errorf("invalid evidence inventory group key %q", key)
		}
		common.receipt.Group = key
		inventory, err := c.bindAcceptedInventory(ctx, spec, common, groups[key], progress)
		if err != nil {
			return nil, fmt.Errorf("evidence inventory group %q: %w", key, err)
		}
		for id := range inventory.hashes {
			if previous := seen[id]; previous != "" {
				return nil, fmt.Errorf("inventory source %q belongs to both %q and %q", id, previous, key)
			}
			seen[id] = key
		}
		inventories = append(inventories, inventory)
	}
	return inventories, nil
}

func (c *Coordinator) bindAcceptedInventory(ctx context.Context, spec *EvidenceInventorySpec, inventory acceptedInventory, value any, progress *runtimeValidationProgress) (acceptedInventory, error) {
	ids, err := resolveJSONPointer(value, spec.IDsPointer)
	if err != nil {
		return inventory, fmt.Errorf("inventory source IDs: %w", err)
	}
	encoded, err := json.Marshal(ids)
	if err != nil || json.Unmarshal(encoded, &inventory.ids) != nil || inventory.ids == nil {
		return inventory, fmt.Errorf("inventory %s must be an array of task IDs", spec.IDsPointer)
	}
	if len(inventory.ids) > spec.MaxSources {
		return inventory, fmt.Errorf("inventory %s has %d sources, exceeding the limit of %d", spec.IDsPointer, len(inventory.ids), spec.MaxSources)
	}
	seen := make(map[string]bool, len(inventory.ids))
	for _, id := range inventory.ids {
		if strings.TrimSpace(id) != id || id == "" || seen[id] {
			return inventory, fmt.Errorf("inventory %s contains a duplicate or invalid source ID %q", spec.IDsPointer, id)
		}
		seen[id] = true
	}
	hashes, err := resolveJSONPointer(value, spec.HashesPointer)
	if err != nil {
		return inventory, fmt.Errorf("inventory source hashes: %w", err)
	}
	if inventory.hashes, err = inventorySourceHashes(spec, hashes); err != nil {
		return inventory, err
	}
	if (spec.isGrouped() && !spec.isExpansion() || spec.Direct) && len(inventory.hashes) != len(inventory.ids) {
		return inventory, fmt.Errorf("inventory %s must contain a hash for exactly each fan-in source", spec.HashesPointer)
	}
	for _, id := range inventory.ids {
		item := c.todoItemByID(id)
		if item == nil || item.Status != TaskDone || item.TypedResult == nil || !taskResultStatusIsSuccessful(item.TypedResult.Status) {
			return inventory, fmt.Errorf("inventory source %q is missing or has no accepted result", id)
		}
		payload := item.TypedResult.StructuredPayload
		if spec.Direct && payload == nil {
			if err := c.validateInventoryActionReceipt(item, inventory.origins, inventory.hashes[id]); err != nil {
				return inventory, fmt.Errorf("inventory source %q: %w", id, err)
			}
		} else {
			if payload == nil || inventory.hashes[id] == "" || payload.SHA256 != inventory.hashes[id] {
				return inventory, fmt.Errorf("inventory source %q payload hash mismatch", id)
			}
			if err := c.validateInventoryResultReceipt(item, inventory.origins); err != nil {
				return inventory, fmt.Errorf("inventory source %q: %w", id, err)
			}
		}
		if err := c.validateAcceptedDependencyPayloadWithContext(ctx, item); err != nil {
			return inventory, fmt.Errorf("inventory source %q: %w", id, err)
		}
		progress.checked("task " + id)
	}
	return inventory, nil
}

func inventorySourceHashes(spec *EvidenceInventorySpec, value any) (map[string]string, error) {
	if spec.isGrouped() {
		entries, ok := value.(map[string]any)
		if !ok || len(entries) > maxConfiguredEvidenceSources {
			return nil, fmt.Errorf("inventory %s must contain a bounded object of source hashes", spec.HashesPointer)
		}
		hashes := make(map[string]string, len(entries))
		for id, raw := range entries {
			digest, ok := raw.(string)
			if id == "" || strings.TrimSpace(id) != id || !ok || !validCollectionDigest(digest) {
				return nil, fmt.Errorf("inventory %s contains an invalid hash entry for source %q", spec.HashesPointer, id)
			}
			hashes[id] = digest
		}
		return hashes, nil
	}
	var entries []struct {
		TaskID string `json:"task_id"`
		Hash   string `json:"payload_sha256"`
	}
	encoded, err := json.Marshal(value)
	if err != nil || json.Unmarshal(encoded, &entries) != nil || entries == nil || len(entries) > maxConfiguredEvidenceSources {
		return nil, fmt.Errorf("inventory %s must contain a bounded array of source hashes", spec.HashesPointer)
	}
	hashes := make(map[string]string, len(entries))
	for _, entry := range entries {
		if _, exists := hashes[entry.TaskID]; exists || entry.TaskID == "" || entry.Hash == "" {
			return nil, fmt.Errorf("inventory %s contains a duplicate or invalid hash entry for source %q", spec.HashesPointer, entry.TaskID)
		}
		hashes[entry.TaskID] = entry.Hash
	}
	return hashes, nil
}

func (c *Coordinator) validateInventoryResultReceipt(item *TodoItem, origins map[string]string) error {
	snapshot, _ := c.terminalRunInputs(coordinatorRuntimeRunID(c))
	run := taskOutputOriginRun(coordinatorRuntimeRunID(c), item.ID, []map[string]string{origins})
	receipt := latestSuccessfulExecutionReceipt(item, run)
	if snapshot == nil || receipt == nil || receipt.TaskID != item.ID || item.TypedResult.TaskID != item.ID ||
		item.RunInputSnapshotID != snapshot.ID || item.RunInputSnapshotHash != snapshot.SnapshotHash ||
		receipt.RunInputSnapshotID != snapshot.ID || receipt.RunInputSnapshotHash != snapshot.SnapshotHash {
		return fmt.Errorf("no accepted receipt from this run and frozen inputs")
	}
	payload := item.TypedResult.StructuredPayload
	if payload == nil || !receiptMatchesResultPayload(receipt, payload) || receipt.ResultValidation != ResultValidationValid {
		return fmt.Errorf("accepted receipt payload hash or validation mismatch")
	}
	return nil
}

// validateInventoryActionReceipt pins a native action source to this run's
// frozen inputs and to the runtime outputs hash the inventory recorded.
func (c *Coordinator) validateInventoryActionReceipt(item *TodoItem, origins map[string]string, want string) error {
	snapshot, _ := c.terminalRunInputs(coordinatorRuntimeRunID(c))
	run := taskOutputOriginRun(coordinatorRuntimeRunID(c), item.ID, []map[string]string{origins})
	receipt := latestSuccessfulExecutionReceipt(item, run)
	if snapshot == nil || receipt == nil || receipt.TaskID != item.ID || item.TypedResult.TaskID != item.ID ||
		item.RunInputSnapshotID != snapshot.ID || item.RunInputSnapshotHash != snapshot.SnapshotHash ||
		receipt.RunInputSnapshotID != snapshot.ID || receipt.RunInputSnapshotHash != snapshot.SnapshotHash {
		return fmt.Errorf("no accepted receipt from this run and frozen inputs")
	}
	_, digest, err := hashCanonicalRuntimeOutputs(item.TypedResult.RuntimeOutputs)
	if err != nil || want == "" || digest != want || digest != item.TypedResult.RuntimeOutputsHash || digest != receipt.RuntimeOutputsHash {
		return fmt.Errorf("runtime outputs hash mismatch")
	}
	return nil
}

func (i acceptedInventory) childBinding(id string) EvidenceInventoryBinding {
	binding := i.receipt
	binding.SourceTaskID, binding.SourceHash = id, i.hashes[id]
	return binding
}

func (c *Coordinator) inventoryChildren(contractID string, inventory acceptedInventory) (map[string]*TodoItem, error) {
	children := make(map[string]*TodoItem, len(inventory.ids))
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID != contractID {
			continue
		}
		binding := item.EvidenceInventoryBinding
		if binding != nil && inventory.receipt.Group != "" && binding.Group != inventory.receipt.Group {
			continue
		}
		if binding == nil || !slices.Contains(inventory.ids, binding.SourceTaskID) ||
			*binding != inventory.childBinding(binding.SourceTaskID) ||
			!slices.Equal(item.EvidenceFrom, []string{binding.SourceTaskID}) {
			return nil, fmt.Errorf("inventory expansion %q has a stale or unrelated child %q", contractID, item.ID)
		}
		if children[binding.SourceTaskID] != nil {
			return nil, fmt.Errorf("inventory expansion %q has duplicate children for source %q", contractID, binding.SourceTaskID)
		}
		children[binding.SourceTaskID] = item
	}
	return children, nil
}

func (c *Coordinator) expandEvidenceInventory(ctx context.Context, task TaskDef) ([]TaskDef, error) {
	inventories, err := c.loadAcceptedInventories(ctx, task.EvidenceInventory)
	if err != nil {
		return nil, err
	}
	if task.EvidenceInventory.isGrouped() {
		known := make(map[string]bool, len(inventories))
		for _, inventory := range inventories {
			known[inventory.receipt.Group] = true
		}
		for _, item := range c.taskTracker.TodoList().Items() {
			if item != nil && item.ContractID == task.ContractID {
				binding := item.EvidenceInventoryBinding
				if binding == nil || !known[binding.Group] {
					return nil, fmt.Errorf("inventory expansion %q has an unbound group on task %q", task.ContractID, item.ID)
				}
			}
		}
	}
	var rows []TaskDef
	progress := c.beginRuntimeValidation("inventory_expansion", "")
	defer progress.close()
	for _, inventory := range inventories {
		rows, err = c.expandEvidenceInventoryGroup(ctx, task, inventory, rows, progress)
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func (c *Coordinator) expandEvidenceInventoryGroup(ctx context.Context, task TaskDef, inventory acceptedInventory, rows []TaskDef, progress *runtimeValidationProgress) ([]TaskDef, error) {
	children, err := c.inventoryChildren(task.ContractID, inventory)
	if err != nil {
		return nil, err
	}
	offset := len(rows)
	for _, id := range inventory.ids {
		if child := children[id]; child != nil {
			if !isTerminalTaskStatus(child.Status) {
				return nil, fmt.Errorf("inventory child %q for source %q is %s; finish or resume it before continuing", child.ID, id, child.Status)
			}
			// Ordering depends on settlement. The fan-in still requires
			// successful accepted evidence from every child.
			if child.Status != TaskDone {
				continue
			}
			if child.TypedResult == nil || !taskResultStatusIsSuccessful(child.TypedResult.Status) {
				return nil, fmt.Errorf("inventory child %q for source %q has no accepted result", child.ID, id)
			}
			if err := c.validateInventoryResultReceipt(child, inventory.origins); err != nil {
				return nil, fmt.Errorf("inventory child %q: %w", child.ID, err)
			}
			if err := c.validateAcceptedDependencyPayloadWithContext(ctx, child); err != nil {
				return nil, fmt.Errorf("inventory child %q: %w", child.ID, err)
			}
			progress.checked("task " + child.ID)
			continue
		}
		row := task
		row.Goal = strings.ReplaceAll(task.EvidenceInventory.Goal, "{source_task_id}", id)
		row.EvidenceFrom = []string{id}
		row.EvidenceInventoryBinding = new(inventory.childBinding(id))
		if len(rows) > offset {
			row.OrderAfter = []int{len(rows) - 1}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (c *Coordinator) bindInventoryEvidence(ctx context.Context, tasks []TaskDef) ([]TaskDef, error) {
	for i := range tasks {
		task := &tasks[i]
		spec := task.EvidenceInventory
		if spec == nil || spec.isExpansion() {
			continue
		}
		if spec.isGrouped() && task.EvidenceInventoryBinding != nil && task.EvidenceInventoryBinding.Group != "" {
			continue
		}
		if len(task.EvidenceFrom) > 0 {
			return nil, fmt.Errorf("contract %q owns evidence_from; omit it", task.ContractID)
		}
		if spec.fromContracts() {
			ids, fingerprint, err := c.contractSourceIDs(spec)
			if err != nil {
				return nil, fmt.Errorf("contract %q: %w", task.ContractID, err)
			}
			task.EvidenceFrom, task.EvidenceInventoryBinding = ids, &EvidenceInventoryBinding{SourceHash: fingerprint}
			continue
		}
		ids, binding, err := c.inventoryFanIn(ctx, spec)
		if err != nil {
			return nil, err
		}
		task.EvidenceFrom, task.EvidenceInventoryBinding = ids, binding
	}
	return tasks, nil
}

func (c *Coordinator) inventoryFanIn(ctx context.Context, spec *EvidenceInventorySpec) ([]string, *EvidenceInventoryBinding, error) {
	inventory, err := c.loadAcceptedInventory(ctx, spec)
	if err != nil {
		return nil, nil, err
	}
	if spec.Direct {
		return slices.Clone(inventory.ids), new(inventory.receipt), nil
	}
	childContract := c.inventoryContract(spec.FromFanOut)
	required, err := c.loadAcceptedInventory(ctx, childContract.EvidenceInventory)
	if err != nil {
		return nil, nil, err
	}
	ids, err := c.bindInventoryFanInGroup(ctx, childContract.ID, inventory, required)
	return ids, new(inventory.receipt), err
}

func (c *Coordinator) bindInventoryFanInGroup(ctx context.Context, childContractID string, inventory, required acceptedInventory) ([]string, error) {
	if required.receipt != inventory.receipt {
		return nil, fmt.Errorf("required sources belong to a different evidence inventory group")
	}
	children, err := c.inventoryChildren(childContractID, required)
	if err != nil {
		return nil, err
	}
	ids := slices.Clone(inventory.ids)
	progress := c.beginRuntimeValidation("inventory_fan_in", "")
	defer progress.close()
	for _, id := range required.ids {
		if !slices.Contains(inventory.ids, id) {
			return nil, fmt.Errorf("required inventory source %q is absent from the fan-in list", id)
		}
		child := children[id]
		if child == nil || child.Status != TaskDone || child.TypedResult == nil || !taskResultStatusIsSuccessful(child.TypedResult.Status) {
			return nil, fmt.Errorf("required inventory source %q has no accepted %s child", id, childContractID)
		}
		if err := c.validateInventoryResultReceipt(child, inventory.origins); err != nil {
			return nil, fmt.Errorf("inventory child %q: %w", child.ID, err)
		}
		if err := c.validateAcceptedDependencyPayloadWithContext(ctx, child); err != nil {
			return nil, fmt.Errorf("inventory child %q: %w", child.ID, err)
		}
		progress.checked("task " + child.ID)
		ids = append(ids, child.ID)
	}
	return ids, nil
}

func (c *Coordinator) expandInventoryFanInGroups(ctx context.Context, task TaskDef) ([]TaskDef, error) {
	spec := task.EvidenceInventory
	inventories, err := c.loadAcceptedInventories(ctx, spec)
	if err != nil {
		return nil, err
	}
	childContract := c.inventoryContract(spec.FromFanOut)
	required, err := c.loadAcceptedInventories(ctx, childContract.EvidenceInventory)
	if err != nil {
		return nil, err
	}
	if len(inventories) != len(required) {
		return nil, fmt.Errorf("evidence inventory fan-in has different required groups")
	}
	previous := make(map[string]*TodoItem)
	for _, item := range c.taskTracker.TodoList().Items() {
		if item == nil || item.ContractID != task.ContractID {
			continue
		}
		binding := item.EvidenceInventoryBinding
		if binding == nil || binding.Group == "" || previous[binding.Group] != nil {
			return nil, fmt.Errorf("duplicate or unbound evidence inventory report %q", item.ID)
		}
		previous[binding.Group] = item
	}
	var rows []TaskDef
	for index, inventory := range inventories {
		group := inventory.receipt.Group
		ids, err := c.bindInventoryFanInGroup(ctx, childContract.ID, inventory, required[index])
		if err != nil {
			return nil, fmt.Errorf("evidence inventory group %q: %w", group, err)
		}
		if item := previous[group]; item != nil {
			if *item.EvidenceInventoryBinding != inventory.receipt || !slices.Equal(item.EvidenceFrom, ids) {
				return nil, fmt.Errorf("evidence inventory group %q changed binding", group)
			}
			if item.Status != TaskDone || item.TypedResult == nil || !taskResultStatusIsSuccessful(item.TypedResult.Status) {
				return nil, fmt.Errorf("finish or repair existing evidence inventory group %q before continuing", group)
			}
			if err := c.validateInventoryResultReceipt(item, inventory.origins); err != nil {
				return nil, err
			}
			if err := c.validateAcceptedDependencyPayloadWithContext(ctx, item); err != nil {
				return nil, err
			}
			delete(previous, group)
			continue
		}
		row := task
		row.EvidenceFrom = ids
		row.EvidenceInventoryBinding = new(inventory.receipt)
		rows = append(rows, row)
	}
	if len(previous) != 0 {
		return nil, fmt.Errorf("unplanned evidence inventory group already exists")
	}
	return rows, nil
}

func (c *Coordinator) inventoryContract(id string) TaskDef {
	for _, contract := range c.session.ContractTasks {
		if contractEdgeKey(contract.ID) == contractEdgeKey(id) {
			return contract
		}
	}
	return TaskDef{}
}

type inventoryReplayValidation struct {
	expansions map[string]bool
	fanIns     map[string]string
	plans      map[*EvidenceInventorySpec][]acceptedInventory
}

func newInventoryReplayValidation() inventoryReplayValidation {
	return inventoryReplayValidation{
		expansions: make(map[string]bool), fanIns: make(map[string]string),
		plans: make(map[*EvidenceInventorySpec][]acceptedInventory),
	}
}

func (c *Coordinator) validateInventoryOccurrences(ctx context.Context, items []*TodoItem) error {
	validation := newInventoryReplayValidation()
	for _, item := range items {
		if item == nil || IsPrimaryOccurrence(item) {
			continue
		}
		if err := c.validateInventoryOccurrence(ctx, item, validation); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) validateInventoryOccurrence(ctx context.Context, item *TodoItem, validation inventoryReplayValidation) error {
	binding := item.EvidenceInventoryBinding
	contract := c.inventoryContract(item.ContractID)
	spec := contract.EvidenceInventory
	if binding == nil && spec == nil {
		return nil
	}
	if binding == nil || spec == nil {
		return fmt.Errorf("task %q differs from the frozen evidence inventory contract", item.ID)
	}
	if spec.isGrouped() != (binding.Group != "") {
		return fmt.Errorf("task %q differs from the frozen evidence inventory group", item.ID)
	}
	if spec.fromContracts() {
		ids, fingerprint, err := c.contractSourceIDs(spec)
		if err != nil {
			return fmt.Errorf("task %q: %w", item.ID, err)
		}
		if binding.SourceHash != fingerprint || !slices.Equal(ids, item.EvidenceFrom) {
			return fmt.Errorf("task %q evidence no longer matches its frozen contract source binding", item.ID)
		}
		return nil
	}
	key := contract.ID + "\x00" + binding.Group
	if spec.isExpansion() {
		if validation.expansions[key] {
			return nil
		}
		inventory, err := c.selectAcceptedInventory(ctx, spec, binding.Group, validation.plans)
		if err != nil {
			return err
		}
		children, err := c.inventoryChildren(contract.ID, inventory)
		if err != nil {
			return err
		}
		child := children[binding.SourceTaskID]
		if child == nil || child.ID != item.ID {
			return fmt.Errorf("task %q has no canonical evidence inventory child binding", item.ID)
		}
		validation.expansions[key] = true
		return nil
	}
	if spec.isGrouped() {
		if previous := validation.fanIns[key]; previous != "" && previous != item.ID {
			return fmt.Errorf("tasks %q and %q share evidence inventory group %q", previous, item.ID, binding.Group)
		}
		validation.fanIns[key] = item.ID
	}
	inventory, err := c.selectAcceptedInventory(ctx, spec, binding.Group, validation.plans)
	if err != nil {
		return err
	}
	if spec.Direct {
		if *binding != inventory.receipt || !slices.Equal(inventory.ids, item.EvidenceFrom) {
			return fmt.Errorf("task %q evidence no longer matches its frozen inventory binding", item.ID)
		}
		return nil
	}
	childContract := c.inventoryContract(spec.FromFanOut)
	required, err := c.selectAcceptedInventory(ctx, childContract.EvidenceInventory, binding.Group, validation.plans)
	if err != nil {
		return err
	}
	ids, err := c.bindInventoryFanInGroup(ctx, childContract.ID, inventory, required)
	if err != nil {
		return err
	}
	if *binding != inventory.receipt || !slices.Equal(ids, item.EvidenceFrom) {
		return fmt.Errorf("task %q evidence no longer matches its frozen inventory binding", item.ID)
	}
	return nil
}

func (c *Coordinator) selectAcceptedInventory(ctx context.Context, spec *EvidenceInventorySpec, group string, plans map[*EvidenceInventorySpec][]acceptedInventory) (acceptedInventory, error) {
	inventories, ok := plans[spec]
	if !ok {
		var err error
		inventories, err = c.loadAcceptedInventories(ctx, spec)
		if err != nil {
			return acceptedInventory{}, err
		}
		plans[spec] = inventories
	}
	for _, inventory := range inventories {
		if inventory.receipt.Group == group {
			return inventory, nil
		}
	}
	return acceptedInventory{}, fmt.Errorf("evidence inventory group %q is absent from its verified plan", group)
}
