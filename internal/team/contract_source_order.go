package team

import (
	"fmt"
	"strings"
)

// contractSourceOrderViolation reports why a contract that consumes the
// accepted result of source can never be admitted: the source belongs to a
// later workflow phase, or both are required in one phase, whose required
// contracts are dispatched as a single batch before any of them has a result.
// It is declarative and team-neutral: it compares only declared phases and the
// optional flag. An empty string means the ordering can be satisfied.
func contractSourceOrderViolation(phases []Phase, consumer, source TaskDef) string {
	rank := make(map[Phase]int, len(phases))
	for i, phase := range phases {
		rank[phase] = i
	}
	consumerRank, consumerOK := rank[consumer.Phase]
	sourceRank, sourceOK := rank[source.Phase]
	if !consumerOK || !sourceOK {
		return ""
	}
	switch {
	case sourceRank > consumerRank:
		return fmt.Sprintf("contract %q needs accepted results from %q, which belongs to the later phase %s",
			consumer.ID, source.ID, source.Phase)
	case sourceRank == consumerRank && !source.Optional && !consumer.Optional:
		return fmt.Sprintf("contract %q needs accepted evidence from %q before their shared required phase batch",
			consumer.ID, source.ID)
	}
	return ""
}

// declaredContractSources lists the declared contracts whose accepted results
// the consumer needs before it can be dispatched.
func declaredContractSources(declared map[string]TaskDef, consumer TaskDef) []TaskDef {
	var ids []string
	if spec := consumer.EvidenceInventory; spec != nil {
		if spec.fromContracts() {
			ids = append(ids, spec.Contracts...)
		} else if spec.TaskID != "" {
			ids = append(ids, spec.TaskID)
		}
	}
	if consumer.FanOut != nil && strings.TrimSpace(consumer.FanOut.SourceArtifact.TaskID) != "" {
		ids = append(ids, consumer.FanOut.SourceArtifact.TaskID)
	}
	var sources []TaskDef
	for _, id := range ids {
		if source, ok := declared[contractEdgeKey(id)]; ok {
			sources = append(sources, source)
		}
	}
	return sources
}

// validateContractSourceOrder is the load-time check for every declared
// source dependency; validateContractSources repeats the evidence-inventory
// part at admission.
func validateContractSourceOrder(session *TeamSession) []ContractFinding {
	phases, err := normalizeWorkflowPhases(session.Config.Workflow.Phases)
	if err != nil || len(phases) == 0 {
		return nil
	}
	declared := make(map[string]TaskDef, len(session.ContractTasks))
	for _, task := range session.ContractTasks {
		declared[contractEdgeKey(task.ID)] = task
	}
	var findings []ContractFinding
	for index, task := range session.ContractTasks {
		for _, source := range declaredContractSources(declared, task) {
			if message := contractSourceOrderViolation(phases, task, source); message != "" {
				findings = append(findings, errorFinding(fmt.Sprintf("tasks[%d]", index), FindingContractSourceOrder, message))
			}
		}
	}
	return findings
}
