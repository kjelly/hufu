package team

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kjelly/hufu/internal/agent"
)

// EffectiveTaskContract is the immutable, machine-enforced contract attached
// to a dispatched task. Coordinator and worker prose may describe the goal,
// but execution, output, and evidence behavior originate here.
type EffectiveTaskContract struct {
	ID                    string                    `json:"id"`
	Revision              int                       `json:"revision"`
	Hash                  string                    `json:"hash"`
	Agent                 string                    `json:"agent"`
	Execution             ExecutionContract         `json:"execution"`
	OutputMode            string                    `json:"output_mode"`
	SideEffect            SideEffectClass           `json:"side_effect,omitempty"`
	Recovery              RecoveryPolicy            `json:"recovery,omitempty"`
	MaxRetries            int                       `json:"max_retries,omitempty"`
	Action                *Action                   `json:"action,omitempty"`
	FanOut                *FanOutSpec               `json:"fan_out,omitempty"`
	Optional              bool                      `json:"optional,omitempty"`
	InvariantVerification InvariantVerificationMode `json:"invariant_verification,omitempty"`
	OnFailureClasses      []TaskFailureClass        `json:"on_failure_classes,omitempty"`
	DecisionFacts         map[string]any            `json:"decision_facts,omitempty"`
	DecisionArtifacts     []ArtifactRef             `json:"decision_artifacts,omitempty"`
	DecisionBaseRates     []BaseRateEvidence        `json:"decision_base_rates,omitempty"`
	DecisionAssumptions   []DecisionAssumption      `json:"decision_assumptions,omitempty"`
	DecisionProvenance    []EvidenceProvenance      `json:"decision_provenance,omitempty"`
	ContextConstraints    string                    `json:"context_constraints,omitempty"`
	ContextFactRefs       []FactRef                 `json:"context_fact_refs,omitempty"`
	DependsOnContracts    []string                  `json:"depends_on_contracts,omitempty"`
	OnFailureContract     string                    `json:"on_failure_contract,omitempty"`
	DependencyResultView  *DependencyResultViewSpec `json:"dependency_result_view,omitempty"`
}

const effectiveTaskContractRevision = 1

// CompileInitialTaskContracts creates effective contracts for either the full
// initial batch or, when exact batching is disabled, an ordered subset of that
// batch. The coordinator is responsible for ensuring that a subset contains
// only workers that have not already been dispatched in the initial phase.
// It rejects absent, duplicate, and conflicting static contracts before any
// TODO, provider call, or retry accounting can be created.
func CompileInitialTaskContracts(session *TeamSession, tasks []TaskDef) ([]TaskDef, []EffectiveTaskContract, error) {
	if session == nil || !session.Config.Delegation.BindInitialTaskContracts || !matchesInitialContractBatch(tasks, session.Config.Delegation) {
		return tasks, nil, nil
	}
	if err := validateStaticContractEdges(session); err != nil {
		return nil, nil, err
	}
	contracts := make(map[string]TaskDef, len(session.ContractTasks))
	for _, contract := range session.ContractTasks {
		name := strings.ToLower(strings.TrimSpace(contract.Agent))
		if name == "" {
			return nil, nil, fmt.Errorf("initial task contract is missing an agent name")
		}
		if _, exists := contracts[name]; exists {
			return nil, nil, fmt.Errorf("initial task contract is duplicated for agent %q", contract.Agent)
		}
		contracts[name] = contract
	}

	bound := append([]TaskDef(nil), tasks...)
	effective := make([]EffectiveTaskContract, 0, len(bound))
	for i := range bound {
		if bound[i].CatalogAction != nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(bound[i].Agent))
		contract, ok := contracts[name]
		if !ok {
			return nil, nil, fmt.Errorf("initial task contract is missing for agent %q", bound[i].Agent)
		}
		if !executionContractsEqualOrEmpty(bound[i].Execution, contract.Execution) {
			return nil, nil, fmt.Errorf("initial task contract conflict for agent %q: execution", bound[i].Agent)
		}
		if bound[i].OutputMode != "" && bound[i].OutputMode != contract.OutputMode {
			return nil, nil, fmt.Errorf("initial task contract conflict for agent %q: output_mode", bound[i].Agent)
		}
		contractID := strings.TrimSpace(contract.ID)
		if contractID == "" {
			contractID = name
		}
		hash, err := effectiveContractHash(contractID, name, contract.Execution, contract.OutputMode, contract.SideEffect, contract.Recovery, contract.MaxRetries, contract.Action, contract.FanOut, contract.Optional, contract)
		if err != nil {
			return nil, nil, fmt.Errorf("hash initial task contract %q: %w", contractID, err)
		}
		view, err := contract.DependencyResultView.normalized()
		if err != nil {
			return nil, nil, err
		}
		if err := validateDependencyResultViewTask(contract, session.Agents[strings.ToLower(strings.TrimSpace(contract.Agent))], false); err != nil {
			return nil, nil, err
		}
		if err := bindStaticTaskContext(&bound[i], contract, hash); err != nil {
			return nil, nil, err
		}
		bound[i].Execution = cloneExecutionContract(contract.Execution)
		bound[i].OutputMode = contract.OutputMode
		bound[i].SideEffect = contract.SideEffect
		bound[i].Recovery = contract.Recovery
		bound[i].MaxRetries = contract.MaxRetries
		bound[i].Phase = contract.Phase
		bound[i].Action = cloneActionPtr(contract.Action)
		bound[i].FanOut = cloneFanOutSpec(contract.FanOut)
		bound[i].EvidenceInventory = contract.EvidenceInventory
		bound[i].Optional = contract.Optional
		bound[i].InvariantVerification = contract.InvariantVerification
		bound[i].OnFailureClasses = append([]TaskFailureClass(nil), contract.OnFailureClasses...)
		applyStaticVerificationContract(&bound[i], contract)
		applyStaticDecisionEvidenceContract(&bound[i], contract)
		bound[i].ResultContract = contract.ResultContract.clone()
		bound[i].DependencyResultView = view
		bound[i].ID = contractID
		bound[i].ContractID = contractID
		bound[i].ContractHash = hash
		bound[i].ContractRevision = dependencyContractRevision(view)
		contextConstraints, contextRefs := staticTaskContext(contract)
		effective = append(effective, EffectiveTaskContract{ID: contractID, Revision: dependencyContractRevision(view), DependencyResultView: view.clone(), Hash: hash, Agent: name, Execution: cloneExecutionContract(contract.Execution), OutputMode: contract.OutputMode, SideEffect: contract.SideEffect, Recovery: contract.Recovery, MaxRetries: contract.MaxRetries, Action: cloneActionPtr(contract.Action), FanOut: cloneFanOutSpec(contract.FanOut), Optional: contract.Optional, InvariantVerification: contract.InvariantVerification, OnFailureClasses: append([]TaskFailureClass(nil), contract.OnFailureClasses...), DecisionFacts: cloneDecisionFacts(contract.DecisionFacts), DecisionArtifacts: append([]ArtifactRef(nil), contract.DecisionArtifacts...), DecisionBaseRates: cloneBaseRateEvidence(contract.DecisionBaseRates), DecisionAssumptions: cloneDecisionAssumptions(contract.DecisionAssumptions), DecisionProvenance: cloneEvidenceProvenance(contract.DecisionProvenance), ContextConstraints: contextConstraints, ContextFactRefs: contextRefs, DependsOnContracts: append([]string(nil), contract.DependsOnContracts...), OnFailureContract: contract.OnFailureContract})
	}
	if err := bindStaticContractEdges(session, bound); err != nil {
		return nil, nil, err
	}
	return bound, effective, nil
}

// CompileTaskGoalContracts replaces coordinator-authored execution/output
// fields with an opt-in static contract selected by an exact contract ID. The
// coordinator continues to own the goal prose, but free-form text never
// selects an execution contract.
//
// A matching template is deliberately authoritative instead of a conflict
// error: a coordinator may send a generic schema default that is irrelevant to
// the team-selected contract. The runtime discards that value before policy
// validation, TODO creation, or worker startup.
func CompileTaskGoalContracts(session *TeamSession, tasks []TaskDef) ([]TaskDef, []EffectiveTaskContract, error) {
	if session == nil || !session.Config.Delegation.BindTaskGoalContracts {
		return tasks, nil, nil
	}
	bound := append([]TaskDef(nil), tasks...)
	effective := make([]EffectiveTaskContract, 0, len(bound))
	if err := validateStaticContractEdges(session); err != nil {
		return nil, nil, err
	}
	contracts := make(map[string]TaskDef, len(session.ContractTasks))
	for _, contract := range session.ContractTasks {
		contractID := strings.TrimSpace(contract.ID)
		if contractID == "" {
			return nil, nil, fmt.Errorf("task contract for agent %q is missing an id", contract.Agent)
		}
		key := strings.ToLower(contractID)
		if _, exists := contracts[key]; exists {
			return nil, nil, fmt.Errorf("task contract ID %q is duplicated", contractID)
		}
		contracts[key] = contract
	}
	for i := range bound {
		// A catalog task's contract is its catalog entry; a static contract
		// bound by agent name must never take it over.
		if bound[i].CatalogAction != nil {
			continue
		}
		contractID := strings.TrimSpace(bound[i].ContractID)
		if contractID == "" {
			return nil, nil, fmt.Errorf("task for agent %q must provide contract_id", bound[i].Agent)
		}
		contract, ok := contracts[strings.ToLower(contractID)]
		if !ok {
			return nil, nil, fmt.Errorf("task contract %q is not configured", contractID)
		}
		if !strings.EqualFold(strings.TrimSpace(contract.Agent), strings.TrimSpace(bound[i].Agent)) {
			return nil, nil, fmt.Errorf("task contract %q belongs to agent %q, not %q", contractID, contract.Agent, bound[i].Agent)
		}
		contractID = strings.TrimSpace(contract.ID)
		hash, err := effectiveContractHash(contractID, strings.ToLower(strings.TrimSpace(contract.Agent)), contract.Execution, contract.OutputMode, contract.SideEffect, contract.Recovery, contract.MaxRetries, contract.Action, contract.FanOut, contract.Optional, contract)
		if err != nil {
			return nil, nil, fmt.Errorf("hash task goal contract %q: %w", contractID, err)
		}
		view, err := contract.DependencyResultView.normalized()
		if err != nil {
			return nil, nil, err
		}
		if err := validateDependencyResultViewTask(contract, session.Agents[strings.ToLower(strings.TrimSpace(contract.Agent))], false); err != nil {
			return nil, nil, err
		}
		if err := bindStaticTaskContext(&bound[i], contract, hash); err != nil {
			return nil, nil, err
		}
		bound[i].Execution = cloneExecutionContract(contract.Execution)
		bound[i].OutputMode = contract.OutputMode
		bound[i].SideEffect = contract.SideEffect
		bound[i].Recovery = contract.Recovery
		bound[i].MaxRetries = contract.MaxRetries
		bound[i].Phase = contract.Phase
		bound[i].Action = cloneActionPtr(contract.Action)
		bound[i].FanOut = cloneFanOutSpec(contract.FanOut)
		bound[i].EvidenceInventory = contract.EvidenceInventory
		bound[i].Optional = contract.Optional
		bound[i].InvariantVerification = contract.InvariantVerification
		bound[i].OnFailureClasses = append([]TaskFailureClass(nil), contract.OnFailureClasses...)
		applyStaticVerificationContract(&bound[i], contract)
		applyStaticDecisionEvidenceContract(&bound[i], contract)
		bound[i].ResultContract = contract.ResultContract.clone()
		bound[i].DependencyResultView = view
		bound[i].ID = contractID
		bound[i].ContractID = contractID
		bound[i].ContractHash = hash
		bound[i].ContractRevision = dependencyContractRevision(view)
		contextConstraints, contextRefs := staticTaskContext(contract)
		effective = append(effective, EffectiveTaskContract{ID: contractID, Revision: dependencyContractRevision(view), DependencyResultView: view.clone(), Hash: hash, Agent: strings.ToLower(strings.TrimSpace(contract.Agent)), Execution: cloneExecutionContract(contract.Execution), OutputMode: contract.OutputMode, SideEffect: contract.SideEffect, Recovery: contract.Recovery, MaxRetries: contract.MaxRetries, Action: cloneActionPtr(contract.Action), FanOut: cloneFanOutSpec(contract.FanOut), Optional: contract.Optional, InvariantVerification: contract.InvariantVerification, OnFailureClasses: append([]TaskFailureClass(nil), contract.OnFailureClasses...), DecisionFacts: cloneDecisionFacts(contract.DecisionFacts), DecisionArtifacts: append([]ArtifactRef(nil), contract.DecisionArtifacts...), DecisionBaseRates: cloneBaseRateEvidence(contract.DecisionBaseRates), DecisionAssumptions: cloneDecisionAssumptions(contract.DecisionAssumptions), DecisionProvenance: cloneEvidenceProvenance(contract.DecisionProvenance), ContextConstraints: contextConstraints, ContextFactRefs: contextRefs, DependsOnContracts: append([]string(nil), contract.DependsOnContracts...), OnFailureContract: contract.OnFailureContract})
	}
	if err := bindStaticContractEdges(session, bound); err != nil {
		return nil, nil, err
	}
	return bound, effective, nil
}

// restoreLegacyBoundInvariantVerification repairs the projection-only gap in
// revision-1 bound tasks written before invariant-verification was copied from
// the repository-authored contract. The existing contract hash already
// covered this field, so restoration is permitted only when the complete
// current static contract reproduces the durable hash. No worker-authored or
// prose-derived value is trusted.
func restoreLegacyBoundInvariantVerification(tasks []*TodoItem, contracts []TaskDef) int {
	restored := 0
	for _, item := range tasks {
		if item == nil || item.InvariantVerification != "" || item.ContractID == "" || item.ContractHash == "" || item.ContractRevision != effectiveTaskContractRevision {
			continue
		}
		for _, contract := range contracts {
			if contract.InvariantVerification == "" || !staticContractMatchesID(contract, item.ContractID) {
				continue
			}
			agentName := strings.ToLower(strings.TrimSpace(contract.Agent))
			hash, err := effectiveContractHash(item.ContractID, agentName, contract.Execution, contract.OutputMode, contract.SideEffect, contract.Recovery, contract.MaxRetries, contract.Action, contract.FanOut, contract.Optional, contract)
			if err != nil || hash != item.ContractHash {
				continue
			}
			item.InvariantVerification = contract.InvariantVerification
			restored++
			break
		}
	}
	return restored
}

func staticContractMatchesID(contract TaskDef, id string) bool {
	return strings.EqualFold(strings.TrimSpace(contract.ID), strings.TrimSpace(id))
}

// applyStaticVerificationContract makes verification and progress-criterion
// fields authoritative for a statically selected task contract. A coordinator
// may include generic verify_spec defaults in its delegation call, but those
// defaults must not silently add a worker-side tool call when the team
// contract deliberately declares requires-verification=false (or vice versa).
//
// Kind and Advances are included here rather than left to whatever the live
// dispatch schema happens to accept: the goal-selector `agent` tool schema
// (buildAgentTaskProperties) never exposes either field to the model, so a
// team's static task contract is the only place they can originate from.
// Without this, a team that declares acceptance criteria and wires
// `advances:` on its task contracts would still see those criteria never
// resettable, because the live task the coordinator actually dispatches would
// always carry a zero-value Kind/Advances regardless of what the contract
// says.
func applyStaticVerificationContract(bound *TaskDef, contract TaskDef) {
	if bound == nil {
		return
	}
	bound.Verify = contract.Verify
	bound.VerifyMode = contract.VerifyMode
	bound.VerifySpec = cloneVerificationSpecPtr(contract.VerifySpec)
	bound.Kind = contract.Kind
	bound.Advances = append([]string(nil), contract.Advances...)
}

func applyStaticDecisionEvidenceContract(bound *TaskDef, contract TaskDef) {
	if bound == nil {
		return
	}
	bound.DecisionFacts = cloneDecisionFacts(contract.DecisionFacts)
	bound.DecisionArtifacts = append([]ArtifactRef(nil), contract.DecisionArtifacts...)
	bound.DecisionBaseRates = cloneBaseRateEvidence(contract.DecisionBaseRates)
	bound.DecisionAssumptions = cloneDecisionAssumptions(contract.DecisionAssumptions)
	bound.DecisionProvenance = cloneEvidenceProvenance(contract.DecisionProvenance)
}

func cloneFanOutSpec(src *FanOutSpec) *FanOutSpec {
	if src == nil {
		return nil
	}
	copySpec := *src
	return &copySpec
}

func matchesInitialContractBatch(tasks []TaskDef, policy agent.DelegationPolicy) bool {
	if sameAgentSequence(tasks, policy.InitialBatch) {
		return true
	}
	if policy.RequireExactInitialBatch || len(tasks) == 0 {
		return false
	}
	initial := make(map[string]bool, len(policy.InitialBatch))
	for _, name := range policy.InitialBatch {
		initial[strings.ToLower(strings.TrimSpace(name))] = true
	}
	seen := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		name := strings.ToLower(strings.TrimSpace(task.Agent))
		if name == "" || !initial[name] || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func executionContractsEqualOrEmpty(got, want ExecutionContract) bool {
	if len(got.Steps) == 0 && len(got.ToolSequence) == 0 && got.Kind == "" && !got.RequiresResult && !got.RequiresVerification && got.AllowsReplay == nil && !got.ForbidArtifacts && !got.RequiresEvidence && !got.SubmitAfterRequiredReads && len(got.ToolInputSequence) == 0 && len(got.ToolInputCanonicalSequence) == 0 && len(got.ToolInputTransformSequence) == 0 && got.ToolInputField == "" && len(got.ToolInputValueSequence) == 0 && len(got.ToolExpectedExitCodes) == 0 {
		return true
	}
	left, leftErr := json.Marshal(got)
	right, rightErr := json.Marshal(want)
	return leftErr == nil && rightErr == nil && string(left) == string(right)
}

// Static context is bound once, before fact resolution. The final contract
// binding pass must preserve already-resolved text instead of restoring tokens.
func staticTaskContext(contract TaskDef) (string, []FactRef) {
	if len(contract.FactRefs) == 0 {
		return "", nil
	}
	return contract.Constraints, append([]FactRef(nil), contract.FactRefs...)
}

func bindStaticTaskContext(task *TaskDef, contract TaskDef, hash string) error {
	if len(contract.FactRefs) == 0 || task.ContractHash == hash {
		return nil
	}
	for _, ref := range contract.FactRefs {
		if strings.TrimSpace(ref.Name) == "" || strings.TrimSpace(ref.TaskID) == "" || factRefSelectorCount(ref) != 1 || !strings.Contains(contract.Constraints, "{"+ref.Name+"}") {
			return fmt.Errorf("task contract %q has an invalid static context reference %q: requires name, task_id, and a constraints placeholder", contract.ID, ref.Name)
		}
	}
	task.Constraints = contract.Constraints
	task.FactRefs = append([]FactRef(nil), contract.FactRefs...)
	return nil
}

func effectiveContractHash(id, agent string, execution ExecutionContract, outputMode string, sideEffect SideEffectClass, recovery RecoveryPolicy, maxRetries int, action *Action, fanOut *FanOutSpec, optional bool, evidence ...TaskDef) (string, error) {
	payload := struct {
		ID                    string                    `json:"id"`
		Revision              int                       `json:"revision"`
		Agent                 string                    `json:"agent"`
		Execution             ExecutionContract         `json:"execution"`
		OutputMode            string                    `json:"output_mode"`
		SideEffect            SideEffectClass           `json:"side_effect,omitempty"`
		Recovery              RecoveryPolicy            `json:"recovery,omitempty"`
		MaxRetries            int                       `json:"max_retries,omitempty"`
		Action                any                       `json:"action,omitempty"`
		FanOut                *FanOutSpec               `json:"fan_out,omitempty"`
		Optional              bool                      `json:"optional,omitempty"`
		InvariantVerification InvariantVerificationMode `json:"invariant_verification,omitempty"`
		OnFailureClasses      []TaskFailureClass        `json:"on_failure_classes,omitempty"`
		DecisionFacts         map[string]any            `json:"decision_facts,omitempty"`
		DecisionArtifacts     []ArtifactRef             `json:"decision_artifacts,omitempty"`
		DecisionBaseRates     []BaseRateEvidence        `json:"decision_base_rates,omitempty"`
		DecisionAssumptions   []DecisionAssumption      `json:"decision_assumptions,omitempty"`
		DecisionProvenance    []EvidenceProvenance      `json:"decision_provenance,omitempty"`
		ResultContract        *resultContractSpec       `json:"result_contract,omitempty"`
		ContextConstraints    string                    `json:"context_constraints,omitempty"`
		ContextFactRefs       []FactRef                 `json:"context_fact_refs,omitempty"`
		DependsOnContracts    []string                  `json:"depends_on_contracts,omitempty"`
		OnFailureContract     string                    `json:"on_failure_contract,omitempty"`
		DependencyResultView  *DependencyResultViewSpec `json:"dependency_result_view,omitempty"`
		EvidenceInventory     *EvidenceInventorySpec    `json:"evidence_inventory,omitempty"`
	}{id, effectiveTaskContractRevision, agent, execution, outputMode, sideEffect, recovery, maxRetries, actionContractIdentity(action), cloneFanOutSpec(fanOut), optional, "", nil, nil, nil, nil, nil, nil, nil, "", nil, nil, "", nil, nil}
	if len(evidence) > 0 {
		declared := evidence[0]
		view, err := declared.DependencyResultView.normalized()
		if err != nil {
			return "", err
		}
		payload.DependencyResultView = view
		payload.EvidenceInventory = declared.EvidenceInventory
		payload.Revision = dependencyContractRevision(view)
		payload.DependsOnContracts = append([]string(nil), declared.DependsOnContracts...)
		payload.OnFailureContract = declared.OnFailureContract
		payload.InvariantVerification = declared.InvariantVerification
		payload.OnFailureClasses = append([]TaskFailureClass(nil), declared.OnFailureClasses...)
		payload.DecisionFacts = cloneDecisionFacts(declared.DecisionFacts)
		payload.DecisionArtifacts = append([]ArtifactRef(nil), declared.DecisionArtifacts...)
		payload.DecisionBaseRates = cloneBaseRateEvidence(declared.DecisionBaseRates)
		payload.DecisionAssumptions = cloneDecisionAssumptions(declared.DecisionAssumptions)
		payload.DecisionProvenance = cloneEvidenceProvenance(declared.DecisionProvenance)
		payload.ResultContract = declared.ResultContractSpec.Clone()
		if len(declared.FactRefs) > 0 {
			payload.ContextConstraints = declared.Constraints
			payload.ContextFactRefs = append([]FactRef(nil), declared.FactRefs...)
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func actionContractIdentity(action *Action) any {
	if action == nil {
		return nil
	}
	return struct {
		Capability string                  `json:"capability"`
		Type       string                  `json:"type"`
		Payload    string                  `json:"payload"`
		Bindings   []actionBindingIdentity `json:"input_bindings,omitempty"`
	}{action.Capability, action.Type, action.Payload, canonicalActionBindings(action.InputBindings)}
}

// ValidateTeamTaskContracts validates static contracts without interpreting
// worker/coordinator prose. It is safe to run at load time and from the CLI.
func ValidateTeamTaskContracts(session *TeamSession) []ContractFinding {
	if session == nil {
		return nil
	}
	var findings []ContractFinding
	if err := validateStaticContractEdges(session); err != nil {
		findings = append(findings, contractFinding("contracts", "static_contract_edges_invalid", err.Error()))
	}
	for index, task := range session.ContractTasks {
		findings = append(findings, validateInvariantVerificationContract(session, index, task)...)
		findings = append(findings, dependencyResultViewFindings(session, index, task)...)
		if err := validateActionInputBindings(task.Action, session.RunInputDefinitions); err != nil {
			findings = append(findings, contractFinding(fmt.Sprintf("tasks[%d].action.input-bindings", index), "action_input_binding_invalid", err.Error()))
		}
	}
	if minimum := session.Config.MinimumCoordinatorRounds; minimum > 0 && session.Config.MaxRounds > 0 && session.Config.MaxRounds < minimum {
		findings = append(findings, contractFinding("max-rounds", "max_rounds_below_minimum_coordinator_rounds", fmt.Sprintf("max-rounds (%d) must be at least minimum-coordinator-rounds (%d); coordinator progress and task retry budgets are separate", session.Config.MaxRounds, minimum)))
	}
	for index, invariant := range session.Config.Delegation.TaskGoalInvariants {
		field := fmt.Sprintf("delegation.task-goal-invariants[%d]", index)
		findings = append(findings, validateTaskGoalInvariantContract(field, invariant)...)
	}
	if session.Config.Delegation.BindTaskGoalContracts {
		seenIDs := map[string]bool{}
		for index, task := range session.ContractTasks {
			field := fmt.Sprintf("tasks[%d]", index)
			name := strings.ToLower(strings.TrimSpace(task.Agent))
			if name == "" {
				findings = append(findings, contractFinding(field+".agent", "goal_contract_agent_missing", "goal-selected static contract has no agent"))
				continue
			}
			id := strings.TrimSpace(task.ID)
			if id == "" {
				findings = append(findings, contractFinding(field+".id", "task_contract_id_missing", "statically bound task contracts require an explicit id"))
				continue
			}
			key := strings.ToLower(id)
			if seenIDs[key] {
				findings = append(findings, contractFinding(field+".id", "task_contract_id_duplicate", fmt.Sprintf("static contract ID %q is not unique", id)))
			}
			seenIDs[key] = true
			if strings.TrimSpace(task.WhenGoalContains) != "" {
				findings = append(findings, contractFinding(field+".when-goal-contains", "semantic_contract_selector_forbidden", "when-goal-contains is unsupported; dispatch this contract with contract_id"))
			}
			def := session.Agents[name]
			if def == nil {
				findings = append(findings, contractFinding(field+".agent", "goal_contract_agent_unknown", fmt.Sprintf("goal-selected static contract agent %q is not a loaded worker", task.Agent)))
			} else {
				findings = append(findings, staticContractToolFindings(field, task, def.Tools, def.MCPTools, session.Config.ToolsDenied)...)
			}
			if err := validateTaskOutputMode(task); err != nil {
				findings = append(findings, contractFinding(field+".output_mode", "goal_contract_output_mode", err.Error()))
			}
			findings = append(findings, validateOnFailureClasses(field, task.OnFailureClasses)...)
			if err := bindStaticTaskContext(&TaskDef{}, task, "preflight"); err != nil {
				findings = append(findings, contractFinding(field+".fact_refs", "static_context_invalid", err.Error()))
			}
			for _, finding := range ValidateExecutionContractFull(task, "error").Findings {
				if finding.Severity == FindingSeverityError {
					finding.Field = field + "." + finding.Field
					findings = append(findings, finding)
				}
			}
		}
	}
	if !session.Config.Delegation.BindInitialTaskContracts {
		return findings
	}
	initial := session.Config.Delegation.InitialBatch
	if len(initial) == 0 {
		return []ContractFinding{{Severity: FindingSeverityError, Code: "initial_contract_batch_missing", Field: "delegation.initial-batch", Message: "bind-contracts requires a non-empty initial-batch.agents list"}}
	}
	byAgent := make(map[string]TaskDef)
	for index, task := range session.ContractTasks {
		if session.Config.Delegation.BindTaskGoalContracts {
			// ID-selected contracts are validated above. A team may opt into both
			// modes only when its initial contracts are also explicitly named.
			continue
		}
		field := fmt.Sprintf("tasks[%d]", index)
		name := strings.ToLower(strings.TrimSpace(task.Agent))
		if name == "" {
			findings = append(findings, contractFinding(field+".agent", "initial_contract_agent_missing", "static task contract has no agent"))
			continue
		}
		if _, exists := byAgent[name]; exists {
			findings = append(findings, contractFinding(field+".agent", "initial_contract_duplicate", fmt.Sprintf("multiple static contracts exist for agent %q", task.Agent)))
			continue
		}
		byAgent[name] = task
		def := session.Agents[name]
		if def == nil {
			findings = append(findings, contractFinding(field+".agent", "initial_contract_agent_unknown", fmt.Sprintf("static contract agent %q is not a loaded worker", task.Agent)))
		} else {
			findings = append(findings, staticContractToolFindings(field, task, def.Tools, def.MCPTools, session.Config.ToolsDenied)...)
		}
		if err := validateTaskOutputMode(task); err != nil {
			findings = append(findings, contractFinding(field+".output_mode", "initial_contract_output_mode", err.Error()))
		}
		findings = append(findings, validateOnFailureClasses(field, task.OnFailureClasses)...)
		if err := bindStaticTaskContext(&TaskDef{}, task, "preflight"); err != nil {
			findings = append(findings, contractFinding(field+".fact_refs", "static_context_invalid", err.Error()))
		}
		for _, finding := range ValidateExecutionContractFull(task, "error").Findings {
			if finding.Severity == FindingSeverityError {
				finding.Field = field + "." + finding.Field
				findings = append(findings, finding)
			}
		}
	}
	seenIDs := map[string]bool{}
	for _, name := range initial {
		key := strings.ToLower(strings.TrimSpace(name))
		task, ok := byAgent[key]
		if !ok {
			findings = append(findings, contractFinding("delegation.initial-batch", "initial_contract_missing", fmt.Sprintf("initial worker %q has no static task contract", name)))
			continue
		}
		id := strings.TrimSpace(task.ID)
		if id == "" {
			id = key
		}
		if seenIDs[id] {
			findings = append(findings, contractFinding("tasks", "initial_contract_id_duplicate", fmt.Sprintf("static contract ID %q is not unique", id)))
		}
		seenIDs[id] = true
	}
	return findings
}

func validateInvariantVerificationContract(session *TeamSession, index int, task TaskDef) []ContractFinding {
	mode := task.InvariantVerification
	if mode == "" {
		return nil
	}
	field := fmt.Sprintf("tasks[%d].invariant-verification", index)
	if !validInvariantVerificationMode(mode) {
		return []ContractFinding{contractFinding(field, FindingInvariantVerificationMode, "invariant-verification must be report or gate")}
	}

	var findings []ContractFinding
	if len(session.InvariantCatalog) == 0 {
		findings = append(findings, contractFinding(field, FindingInvariantVerificationCatalog, "invariant-verification requires a non-empty invariants.yaml catalog"))
	}
	if len(session.Config.Workflow.Phases) > 0 && task.Phase != PhaseVerify {
		findings = append(findings, contractFinding(field, FindingInvariantVerificationPhase, "invariant-verification tasks must run in the VERIFY phase"))
	}
	if !task.Execution.RequiresResult {
		findings = append(findings, contractFinding(field, FindingInvariantVerificationResult, "invariant-verification requires execution.requires-result: true"))
	}
	agentDef := session.Agents[normalizedName(task.Agent)]
	if task.Sidecar || task.Summarize || len(task.ModelTopology) > 1 || (agentDef != nil && len(agentDef.ExtraModels) > 0) {
		findings = append(findings, contractFinding(field, FindingInvariantVerificationTopology, "invariant-verification does not support sidecar, summarize, or multi-model execution"))
	}
	if mode == InvariantVerificationGate && task.Optional {
		findings = append(findings, contractFinding(field, FindingInvariantVerificationOptional, "gate invariant-verification task cannot be optional"))
	}
	return findings
}

func validateTaskGoalInvariantContract(field string, invariant agent.TaskGoalInvariant) []ContractFinding {
	var findings []ContractFinding
	if strings.TrimSpace(invariant.ContractID) == "" {
		findings = append(findings, contractFinding(field+".contract-id", "task_goal_invariant_contract_missing", "task-goal invariant must name an exact task contract ID"))
	}
	if len(invariant.RequiredLiterals) == 0 && len(invariant.ForbiddenLiterals) == 0 && len(invariant.RequiredToolSequence) == 0 && len(invariant.ForbiddenExecutionFields) == 0 && invariant.RequiredTaskReference == nil && len(invariant.RequiredTaskReferences) == 0 {
		findings = append(findings, contractFinding(field, "task_goal_invariant_empty", "task-goal invariant must constrain a literal, task reference, or execution contract field"))
	}
	for literalIndex, literal := range append(append([]string(nil), invariant.RequiredLiterals...), invariant.ForbiddenLiterals...) {
		if strings.TrimSpace(literal) == "" {
			findings = append(findings, contractFinding(fmt.Sprintf("%s.literals[%d]", field, literalIndex), "task_goal_invariant_literal_empty", "task-goal invariant literals must not be empty"))
		}
	}
	for fieldIndex, executionField := range invariant.ForbiddenExecutionFields {
		if !knownExecutionContractField(executionField) {
			findings = append(findings, contractFinding(fmt.Sprintf("%s.forbidden-execution-fields[%d]", field, fieldIndex), "task_goal_invariant_execution_field_unknown", "task-goal invariant names an unknown execution contract field"))
		}
	}
	if reference := invariant.RequiredTaskReference; reference != nil {
		findings = append(findings, validateTaskGoalReferenceContract(field+".required-task-reference", *reference)...)
	}
	seenPrefixes := map[string]bool{}
	for index, reference := range invariant.RequiredTaskReferences {
		entryField := fmt.Sprintf("%s.required-task-references[%d]", field, index)
		findings = append(findings, validateTaskGoalReferenceContract(entryField, reference)...)
		prefix := strings.TrimSpace(reference.GoalPrefix)
		if prefix != "" && seenPrefixes[prefix] {
			findings = append(findings, contractFinding(entryField+".goal-prefix", "task_goal_reference_prefix_duplicate", "required task reference prefixes must be distinct"))
		}
		seenPrefixes[prefix] = true
	}
	return findings
}

func validateTaskGoalReferenceContract(field string, reference agent.TaskGoalReference) []ContractFinding {
	var findings []ContractFinding
	if strings.TrimSpace(reference.GoalPrefix) == "" {
		findings = append(findings, contractFinding(field+".goal-prefix", "task_goal_reference_prefix_missing", "required task reference must declare a goal prefix"))
	}
	if strings.TrimSpace(reference.Agent) == "" {
		findings = append(findings, contractFinding(field+".agent", "task_goal_reference_agent_missing", "required task reference must declare a producer agent"))
	}
	if strings.TrimSpace(reference.TaskContains) == "" {
		findings = append(findings, contractFinding(field+".task-contains", "task_goal_reference_selector_missing", "required task reference must declare a task selector"))
	}
	return findings
}

func staticContractToolFindings(field string, task TaskDef, declaredTools string, mcpTools map[string]agent.MCPToolConfig, denied []string) []ContractFinding {
	// An empty worker tool declaration retains legacy "all available" behavior;
	// it cannot be rejected statically. Otherwise every closed/structured tool
	// must be declared by the worker (submit_result is coordinator supplied).
	if strings.TrimSpace(declaredTools) == "" {
		return nil
	}
	allowed := make(map[string]bool)
	for _, tool := range strings.Split(declaredTools, ",") {
		allowed[strings.TrimSpace(tool)] = true
	}
	for name := range mcpTools {
		allowed[name] = true
	}
	deniedSet := make(map[string]bool)
	for _, tool := range denied {
		deniedSet[strings.TrimSpace(tool)] = true
	}
	granted := make(map[string]bool, len(task.Execution.TemplateToolGrants))
	for _, tool := range task.Execution.TemplateToolGrants {
		granted[strings.TrimSpace(tool)] = true
	}
	tools := append([]string(nil), task.Execution.ToolSequence...)
	for _, step := range task.Execution.Steps {
		tools = append(tools, step.Tool)
	}
	var findings []ContractFinding
	for _, tool := range tools {
		tool = strings.TrimSpace(tool)
		if tool == "" || tool == "submit_result" {
			continue
		}
		if deniedSet[tool] && !granted[tool] {
			findings = append(findings, contractFinding(field+".execution", "initial_contract_tool_denied", fmt.Sprintf("contract tool %q is denied by team policy", tool)))
		} else if !allowed[tool] {
			findings = append(findings, contractFinding(field+".execution", "initial_contract_tool_unauthorized", fmt.Sprintf("contract tool %q is not authorized for its worker", tool)))
		}
	}
	return findings
}

func contractFinding(field, code, message string) ContractFinding {
	return ContractFinding{Severity: FindingSeverityError, Code: code, Field: field, Message: message}
}

// knownTaskFailureClasses is the exhaustive TaskFailureClass enum
// (run_result.go), reused here so an "on-failure-classes" typo (e.g.
// "verify" instead of "verification") fails hufu team validate instead of
// silently never matching and stranding the task's on_failure edge.
var knownTaskFailureClasses = []TaskFailureClass{
	FailureContract, FailureEnvironment, FailureExecution, FailureProtocol,
	FailureVerify, FailurePolicy, FailureTimeout, FailureCancelled,
	FailureSemanticRejection, FailureWorkspaceConflict,
	FailureSessionResumeMismatch, FailureIdentityConflict,
}

func validateOnFailureClasses(field string, classes []TaskFailureClass) []ContractFinding {
	var findings []ContractFinding
	for _, class := range classes {
		known := false
		for _, want := range knownTaskFailureClasses {
			if class == want {
				known = true
				break
			}
		}
		if !known {
			findings = append(findings, contractFinding(field+".on-failure-classes", "on_failure_classes_unknown", fmt.Sprintf("on-failure-classes entry %q is not a known failure class", class)))
		}
	}
	return findings
}

func sortedContractFindingMessages(findings []ContractFinding) []string {
	messages := make([]string, 0, len(findings))
	for _, finding := range findings {
		if finding.Severity == FindingSeverityError {
			messages = append(messages, fmt.Sprintf("%s: %s", finding.Field, finding.Message))
		}
	}
	sort.Strings(messages)
	return messages
}
