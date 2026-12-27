package team

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/utils"
)

// dispatchGuide is advisory. Never expand worksets, execute providers or
// authorize a dispatch while formatting a response. Admission still checks
// the complete receipt set, phase, batch and delegation policy.
func (c *Coordinator) dispatchGuide() string {
	w := c.phaseWorkflow
	if !w.Enabled() || c.taskTracker == nil || c.session == nil || c.planDispatchPolicy() != nil {
		return ""
	}
	phase := w.State()
	if phase == PhaseDone {
		return "\n\nWorkflow complete. Call finish."
	}
	hints := w.phaseContractHints[phase] // immutable after workflow construction
	if len(hints) == 0 {
		return ""
	}
	done := make(map[string]bool)
	accepted := make(map[string]*TaskResult)
	// Use the same snapshot for individual results and receipt coverage.
	// A completed child prevents redispatch but cannot unlock a consumer alone.
	items := c.taskTracker.TodoList().Items()
	complete := make(map[string]bool)
	for _, group := range worksetGroupStates(items) {
		complete[group.WorksetID] = group.State == "complete" || group.State == "completed"
	}
	for _, item := range items {
		key := contractEdgeKey(item.ContractID)
		if item.Status == TaskDone {
			done[key] = true
			if binding := item.WorksetBinding; binding != nil && !complete[binding.WorksetID] {
				continue
			}
			if item.TypedResult != nil && taskResultStatusIsSuccessful(item.TypedResult.Status) {
				accepted[key] = item.TypedResult
			}
		}
	}
	// VERIFY can stay open for optional work after its finish gate is met.
	verified := phase == PhaseVerify && w.verificationSatisfied()
	var required, optional []string
	blocked := false
	for _, group := range phaseDispatchGroups(c.session, hints) {
		var lines []string
		ready, mandatory := true, false
		for _, h := range group {
			mandatory = mandatory || !h.Optional
			task := c.inventoryContract(h.ID)
			if done[contractEdgeKey(h.ID)] || !c.dispatchSourcesPresent(task, accepted) {
				ready = false
			}
			line := fmt.Sprintf("contract_id=%q agent=%q", h.ID, h.Agent)
			if task.EvidenceInventory != nil || task.FanOut != nil && task.FanOut.BindSourceEvidence {
				line += " (runtime binds sources; omit evidence_from)"
			}
			lines = append(lines, line)
		}
		if mandatory && verified {
			continue
		}
		if !ready {
			blocked = blocked || mandatory
			continue
		}
		batch := strings.Join(lines, " + ")
		if mandatory {
			required = append(required, batch)
		} else {
			optional = append(optional, batch)
		}
	}
	var guide strings.Builder
	fmt.Fprintf(&guide, "\n\nCurrent phase %s. Dispatch candidates based on completed tasks (subject to admission checks):", phase)
	if len(optional) > 0 {
		fmt.Fprintf(&guide, "\nOptional batch (dispatch all members together): %s", strings.Join(optional, "\nOptional batch (dispatch all members together): "))
	}
	if verified {
		guide.WriteString("\nRequired verification complete. Call finish when no more optional work is needed.")
	} else if blocked {
		guide.WriteString("\nRequired batch awaits prerequisite results.")
	} else if len(required) > 0 {
		fmt.Fprintf(&guide, "\nRequired batch together: %s", strings.Join(required, "; "))
	}
	// A truncated batch could instruct the model to omit a required peer.
	if utf8.RuneCountInString(guide.String()) > statusToolArgsMaxRunes {
		return ""
	}
	return utils.RedactSecrets(guide.String())
}

func (c *Coordinator) dispatchSourcesPresent(task TaskDef, accepted map[string]*TaskResult) bool {
	if f := task.FanOut; f != nil && f.SourceArtifact.TaskID != "" {
		producer := accepted[contractEdgeKey(f.SourceArtifact.TaskID)]
		if producer == nil {
			return false
		}
		_, err := resolveTaskResultArtifact(producer, f.SourceArtifact.Artifact)
		return err == nil
	}
	if !task.EvidenceInventory.fromContracts() {
		return true
	}
	for _, id := range task.EvidenceInventory.Contracts {
		if accepted[contractEdgeKey(id)] != nil {
			continue
		}
		// As in validateContractWorksetSources, an optional workset can be
		// absent only when its producer did not declare the source artifact.
		source := c.inventoryContract(id)
		if !source.Optional || source.FanOut == nil {
			return false
		}
		ref := source.FanOut.SourceArtifact
		producer := accepted[contractEdgeKey(ref.TaskID)]
		if producer == nil {
			return false
		}
		if _, err := resolveTaskResultArtifact(producer, ref.Artifact); !errors.Is(err, errTaskArtifactUndeclared) {
			return false
		}
	}
	return true
}

// Resolve the same edges as admission on disposable selectors. Traverse
// both directions because either endpoint requires the whole component.
func phaseDispatchGroups(session *TeamSession, hints []phaseContractHint) [][]phaseContractHint {
	tasks := make([]TaskDef, len(hints))
	for i, h := range hints {
		tasks[i].ContractID = h.ID
	}
	if bindStaticContractEdges(session, tasks) != nil {
		return nil
	}
	peers := make([][]int, len(tasks))
	for i, task := range tasks {
		targets := task.DependsOn
		if task.OnFailure != nil {
			targets = append(targets, *task.OnFailure)
		}
		for _, j := range targets {
			peers[i] = append(peers[i], j)
			peers[j] = append(peers[j], i)
		}
	}
	var groups [][]phaseContractHint
	seen := make([]bool, len(tasks))
	for i := range tasks {
		if seen[i] {
			continue
		}
		seen[i] = true
		indices := []int{i}
		for n := 0; n < len(indices); n++ {
			for _, j := range peers[indices[n]] {
				if !seen[j] {
					seen[j] = true
					indices = append(indices, j)
				}
			}
		}
		slices.Sort(indices)
		group := make([]phaseContractHint, len(indices))
		for n, j := range indices {
			group[n] = hints[j]
		}
		groups = append(groups, group)
	}
	return groups
}
