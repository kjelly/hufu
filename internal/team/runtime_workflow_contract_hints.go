package team

import (
	"fmt"
	"sort"
	"strings"
)

// phaseContractHint describes one static contract of a workflow phase in the
// terms a coordinator dispatches it: the exact contract ID and agent.
type phaseContractHint struct {
	ID       string
	Agent    string
	Optional bool
	Sources  string
}

func (h phaseContractHint) describe() string {
	optional := ""
	if h.Optional {
		optional = ", optional"
	}
	if h.Sources != "" {
		return fmt.Sprintf("%s (agent %s%s, requires accepted results from %s)", h.ID, h.Agent, optional, h.Sources)
	}
	return fmt.Sprintf("%s (agent %s%s)", h.ID, h.Agent, optional)
}

// addPhaseContractHint records a contract for dispatch diagnostics.
func (w *runtimeWorkflow) addPhaseContractHint(task TaskDef) {
	if w.phaseContractHints == nil {
		w.phaseContractHints = make(map[Phase][]phaseContractHint)
	}
	var sources string
	if task.EvidenceInventory.fromContracts() {
		sources = strings.Join(task.EvidenceInventory.Contracts, ", ")
	}
	hints := append(w.phaseContractHints[task.Phase], phaseContractHint{
		ID: runtimeContractID(task), Agent: strings.ToLower(strings.TrimSpace(task.Agent)),
		Optional: task.Optional, Sources: sources,
	})
	sort.Slice(hints, func(i, j int) bool { return hints[i].ID < hints[j].ID })
	w.phaseContractHints[task.Phase] = hints
}

// phaseContractGuideLocked lists every static contract of the current phase so
// a rejected dispatch can be repaired in one step instead of one contract per
// rejection. The list is sorted, so the same mistake always gets the same
// guidance. w.mu must be held.
func (w *runtimeWorkflow) phaseContractGuideLocked() string {
	hints := w.phaseContractHints[w.state]
	if len(hints) == 0 {
		return ""
	}
	var required, optional []string
	for _, hint := range hints {
		if hint.Optional {
			optional = append(optional, hint.describe())
		} else {
			required = append(required, hint.describe())
		}
	}
	var guide strings.Builder
	fmt.Fprintf(&guide, "; phase %s", w.state)
	if len(optional) > 0 {
		fmt.Fprintf(&guide, " allows separate prerequisite batches before the required batch: %s. Reuse accepted results;", strings.Join(optional, "; "))
	}
	if len(required) > 0 {
		fmt.Fprintf(&guide, " required batch after prerequisites: %s", strings.Join(required, "; "))
	}
	return guide.String()
}

// missingPhaseContractsLocked reports every required contract of the current
// phase that the batch did not dispatch, in contract order. w.mu must be held.
func (w *runtimeWorkflow) missingPhaseContractsLocked(provided map[string]bool) error {
	var missing []string
	for _, hint := range w.phaseContractHints[w.state] {
		if !hint.Optional && !provided[hint.ID] {
			missing = append(missing, hint.describe())
		}
	}
	for contractID := range w.phaseContracts[w.state] {
		if !provided[contractID] && !w.hasPhaseContractHintLocked(contractID) {
			missing = append(missing, contractID)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("workflow phase %s must dispatch static contract %s in the same batch%s",
		w.state, strings.Join(missing, "; "), w.phaseContractGuideLocked())
}

func (w *runtimeWorkflow) hasPhaseContractHintLocked(contractID string) bool {
	for _, hint := range w.phaseContractHints[w.state] {
		if hint.ID == contractID {
			return true
		}
	}
	return false
}
