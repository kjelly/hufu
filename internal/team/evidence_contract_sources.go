package team

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

func (s *EvidenceInventorySpec) fromContracts() bool { return s != nil && len(s.Contracts) > 0 }

func validateContractSources(session *TeamSession, declared map[string]TaskDef, task TaskDef, spec *EvidenceInventorySpec) error {
	invalid := fmt.Errorf("contract %q has incompatible evidence-inventory configuration", task.ID)
	if !session.Config.Delegation.BindTaskGoalContracts || task.FanOut != nil ||
		spec.TaskID != "" || spec.Output != "" || spec.IDsPointer != "" || spec.HashesPointer != "" ||
		spec.GroupsPointer != "" || spec.FromFanOut != "" || spec.Goal != "" || spec.Direct || spec.MaxSources != 0 {
		return invalid
	}
	seen := make(map[string]bool, len(spec.Contracts))
	for _, id := range spec.Contracts {
		key := contractEdgeKey(id)
		source, ok := declared[key]
		if !ok || seen[key] || key == contractEdgeKey(task.ID) || source.EvidenceInventory.isExpansion() {
			return fmt.Errorf("contract %q evidence-inventory names a missing, repeated, self or inventory-expanded contract %q", task.ID, id)
		}
		seen[key] = true
	}
	return nil
}

// contractSourceIDs resolves the evidence sources of a contract-bound task: for
// each named contract, the one accepted task, or every item of a fan-out
// contract. A missing, unfinished or ambiguous source is a specific error. The
// fingerprint pins the resolved ID list for replay.
func (c *Coordinator) contractSourceIDs(spec *EvidenceInventorySpec) ([]string, string, error) {
	var ids []string
	for _, id := range spec.Contracts {
		contract := c.inventoryContract(id)
		fanOut := contract.FanOut != nil
		var found []string
		for _, item := range c.taskTracker.TodoList().Items() {
			if item == nil || contractEdgeKey(item.ContractID) != contractEdgeKey(id) {
				continue
			}
			accepted := item.Status == TaskDone && item.TypedResult != nil && taskResultStatusIsSuccessful(item.TypedResult.Status)
			if !accepted {
				if fanOut || item.Status == TaskPending || item.Status == TaskInProgress {
					return nil, "", fmt.Errorf("source task %s of contract %q is %s, not accepted", item.ID, id, item.Status)
				}
				continue
			}
			found = append(found, item.ID)
		}
		switch {
		case len(found) == 0:
			return nil, "", fmt.Errorf("evidence source contract %q has no accepted task in this run", id)
		case len(found) > 1 && !fanOut:
			return nil, "", fmt.Errorf("evidence source contract %q is ambiguous: accepted tasks %s", id, strings.Join(found, ", "))
		}
		ids = append(ids, found...)
	}
	sum := sha256.Sum256([]byte(strings.Join(ids, "\x00")))
	return slices.Clone(ids), hex.EncodeToString(sum[:]), nil
}
