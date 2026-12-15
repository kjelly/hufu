package team

import (
	"errors"
	"fmt"
	"strings"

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
	for _, item := range c.taskTracker.TodoList().Items() {
		key := contractEdgeKey(item.ContractID)
		if item.Status == TaskDone {
			done[key] = true
			if item.TypedResult != nil && taskResultStatusIsSuccessful(item.TypedResult.Status) {
				accepted[key] = item.TypedResult
			}
		}
	}
	var required, optional []string
	blocked := false
	for _, h := range hints {
		if done[contractEdgeKey(h.ID)] {
			continue
		}
		task := c.inventoryContract(h.ID)
		if !c.dispatchSourcesPresent(task, accepted) {
			if !h.Optional {
				blocked = true
			}
			continue
		}
		line := fmt.Sprintf("contract_id=%q agent=%q", h.ID, h.Agent)
		if task.EvidenceInventory != nil || task.FanOut != nil && task.FanOut.BindSourceEvidence {
			line += " (runtime binds sources; omit evidence_from)"
		}
		if h.Optional {
			optional = append(optional, line)
		} else {
			required = append(required, line)
		}
	}
	var guide strings.Builder
	fmt.Fprintf(&guide, "\n\nCurrent phase %s. Dispatch candidates based on completed tasks (subject to admission checks):", phase)
	if len(optional) > 0 {
		fmt.Fprintf(&guide, "\nOptional prerequisites in separate batches: %s", strings.Join(optional, "; "))
	}
	if blocked {
		guide.WriteString("\nRequired batch awaits prerequisite results.")
	} else if len(required) > 0 {
		fmt.Fprintf(&guide, "\nRequired batch together: %s", strings.Join(required, "; "))
	}
	return utils.TruncateRunes(utils.RedactSecrets(guide.String()), statusToolArgsMaxRunes)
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
