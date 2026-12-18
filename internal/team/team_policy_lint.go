package team

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

// EffectiveTeamContractContext is the runtime policy snapshot after config,
// profile, and CLI overrides have been merged. Nil EnvironmentLookup or an
// empty AllowedPaths slice disables only that environment-dependent check.
type EffectiveTeamContractContext struct {
	Unattended        bool
	ForceMCP          bool
	NoNet             bool
	PlanFirst         *bool
	ExecutionProfile  ExecutionProfile
	Resolved          bool
	AllowedPaths      []string
	EnvironmentLookup func(string) (string, bool)
}

// ValidateTeamPolicyContracts checks domain-neutral team structure and
// machine-readable requirements. It never interprets coordinator/worker prose.
func ValidateTeamPolicyContracts(session *TeamSession) []ContractFinding {
	if session == nil {
		return nil
	}
	var findings []ContractFinding
	for index, task := range session.ContractTasks {
		if err := ValidateTaskDecisionEvidence(task); err != nil {
			findings = append(findings, errorFinding(fmt.Sprintf("tasks[%d].decision-evidence", index), FindingDecisionEvidenceInvalid, err.Error()))
		}
	}
	findings = append(findings, validateDelegationReferences(session)...)
	findings = append(findings, validateAcceptanceRequiredWorkers(session)...)
	findings = append(findings, validateToolPolicy(session.Config.ToolsAllowed, session.Config.ToolsDenied)...)
	seenDefs := make(map[*agent.AgentDef]bool)
	for _, def := range session.Agents {
		if def == nil || seenDefs[def] {
			continue
		}
		seenDefs[def] = true
		for _, name := range strings.Split(def.Tools, ",") {
			name = strings.TrimSpace(name)
			if isLegacyMemoryMutationTool(name) {
				findings = append(findings, ContractFinding{
					Severity: FindingSeverityWarning, Code: FindingDeprecatedMemoryTool,
					Field:   fmt.Sprintf("agents.%s.tools", normalizedName(def.Name)),
					Message: fmt.Sprintf("tool %q is a deprecated explicit compatibility alias; typed task results are the supported memory input", name),
				})
			}
		}
	}
	findings = append(findings, validateRequirements("requires", session.Config.Requirements)...)
	findings = append(findings, validateWorksetAndActionContracts(session)...)
	findings = append(findings, validateActionCatalog(session)...)
	findings = append(findings, validateMCPActionProviders(session)...)

	workers := reachableWorkers(session)
	for _, def := range workers {
		field := fmt.Sprintf("agents.%s.requires", normalizedName(def.Name))
		findings = append(findings, validateRequirements(field, def.Requirements)...)
		findings = append(findings, validateRequiredTools(field, def.Requirements.Tools, def, session.Config)...)
	}
	findings = append(findings, validateTeamRequiredTools(session.Config.Requirements.Tools, workers, session.Config)...)
	return findings
}

func validateAcceptanceRequiredWorkers(session *TeamSession) []ContractFinding {
	if session.Config.AcceptanceSpec == nil {
		return nil
	}
	var findings []ContractFinding
	if session.Config.AcceptanceSpec.RequiredWorkersAcceptGaps && len(session.Config.AcceptanceSpec.RequiredWorkers) == 0 {
		findings = append(findings, ContractFinding{
			Severity: FindingSeverityWarning, Code: FindingRequirementInvalid,
			Field:   "acceptance.required-workers-accept-gaps",
			Message: "required-workers-accept-gaps has no effect without acceptance.required-workers",
		})
	}
	seen := make(map[string]bool)
	for index, name := range session.Config.AcceptanceSpec.RequiredWorkers {
		field := fmt.Sprintf("acceptance.required-workers[%d]", index)
		findings = append(findings, validateWorkerReference(session, field, name)...)
		key := normalizedName(name)
		if key != "" && seen[key] {
			findings = append(findings, errorFinding(field, FindingRequirementInvalid, fmt.Sprintf("worker %q appears more than once in acceptance.required-workers", name)))
		}
		seen[key] = true
	}
	return findings
}

func validateWorksetAndActionContracts(session *TeamSession) []ContractFinding {
	if session == nil {
		return nil
	}
	var findings []ContractFinding
	findings = append(findings, validateStaticTaskReferences(session.ContractTasks)...)
	findings = append(findings, validateContractSourceOrder(session)...)
	fanOutTasks := make(map[string]TaskDef)
	hasWorkset := false
	for index, task := range session.ContractTasks {
		field := fmt.Sprintf("tasks[%d]", index)
		if task.FanOut != nil {
			hasWorkset = true
			findings = append(findings, validateFanOutTaskContract(field, task)...)
			id := strings.TrimSpace(task.ID)
			if id != "" {
				fanOutTasks[normalizeTaskReferenceID(id)] = task
			}
		}
		if task.Action != nil {
			findings = append(findings, validateActionTaskContract(field, task, session)...)
		}
	}
	findings = append(findings, validateWorksetVerificationContracts(session, fanOutTasks)...)
	findings = append(findings, validateInputBoundWorksetAssertions(session)...)
	if session.Config.Unattended && hasWorkset {
		findings = append(findings, validateUnattendedWorksetContract(session)...)
	}
	return findings
}

func validateInputBoundWorksetAssertions(session *TeamSession) []ContractFinding {
	if session == nil || session.Config.AcceptanceSpec == nil {
		return nil
	}
	acceptance := session.Config.AcceptanceSpec
	if acceptance.Mode == string(AcceptanceAdvisory) || session.Config.AcceptanceMode == string(AcceptanceAdvisory) {
		return nil
	}
	worksetSources := make(map[string]bool)
	assertions := make(map[string][]VerificationSpec)
	collect := func(spec VerificationSpec) {
		normalized := NormalizeVerificationSpec(spec, "", "")
		switch normalized.Type {
		case VerifyWorksetComplete:
			worksetSources[normalizeTaskReferenceID(normalized.WorksetSourceTask)] = true
		case VerifyTaskOutputAssert:
			if normalized.Mode != "observation" {
				key := normalizeTaskReferenceID(normalized.WorksetSourceTask)
				assertions[key] = append(assertions[key], normalized)
			}
		}
	}
	for _, spec := range acceptance.Verifications {
		collect(spec)
	}
	for _, criterion := range acceptance.Criteria {
		if criterion.Required {
			collect(criterion.Verify)
		}
	}
	if len(worksetSources) == 0 {
		return nil
	}
	boundProducers := make(map[string]bool)
	for _, task := range session.ContractTasks {
		if task.FanOut == nil || !worksetSources[normalizeTaskReferenceID(task.ID)] {
			continue
		}
		producerID := normalizeTaskReferenceID(task.FanOut.SourceArtifact.TaskID)
		if producerID != "" {
			boundProducers[producerID] = true
		}
	}

	var findings []ContractFinding
	for index, task := range session.ContractTasks {
		if task.Action == nil || len(task.Action.InputBindings) == 0 || !boundProducers[normalizeTaskReferenceID(task.ID)] {
			continue
		}
		valid := false
		for _, spec := range assertions[normalizeTaskReferenceID(task.ID)] {
			if taskOutputAssertionBindsScope(spec, task.Action.InputBindings) {
				valid = true
				break
			}
		}
		if !valid {
			findings = append(findings, errorFinding(
				fmt.Sprintf("tasks[%d].action.input-bindings", index),
				FindingWorksetScopeAssertion,
				fmt.Sprintf("input-bound workset producer %q requires a blocking task_output_assert that proves requested value/hash and satisfied=true", task.ID),
			))
		}
	}
	return findings
}

func taskOutputAssertionBindsScope(spec VerificationSpec, bindings []ActionInputBinding) bool {
	wantInputs := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		wantInputs[strings.TrimSpace(binding.Input)] = struct{}{}
	}
	equalsInputs := make(map[string]bool, len(wantInputs))
	equalsHashes := make(map[string]bool, len(wantInputs))
	satisfied := false
	for _, assertion := range spec.Assertions {
		input := strings.TrimSpace(assertion.Input)
		switch assertion.Op {
		case "equals_input":
			equalsInputs[input] = true
		case "equals_input_hash":
			equalsHashes[input] = true
		case "equals":
			if assertion.Pointer == "/satisfied" {
				value, ok := assertion.Value.(bool)
				satisfied = ok && value
			}
		}
	}
	for input := range wantInputs {
		if input == "" || !equalsInputs[input] || !equalsHashes[input] {
			return false
		}
	}
	return satisfied
}

func validateFanOutTaskContract(field string, task TaskDef) []ContractFinding {
	fanOut := task.FanOut
	if fanOut == nil {
		return nil
	}
	var findings []ContractFinding
	hasSource := strings.TrimSpace(fanOut.Source) != ""
	sourceTaskID := strings.TrimSpace(fanOut.SourceArtifact.TaskID)
	artifactName := strings.TrimSpace(fanOut.SourceArtifact.Artifact)
	hasArtifact := sourceTaskID != "" || artifactName != ""
	if hasSource && hasArtifact {
		findings = append(findings, errorFinding(field+".fan-out", FindingWorksetSourceConflict, "fan-out source and source-artifact are mutually exclusive"))
	}
	if !hasSource && !hasArtifact {
		findings = append(findings, errorFinding(field+".fan-out", FindingWorksetReceiptSource, "fan-out requires source or source-artifact"))
	}
	if hasArtifact && (sourceTaskID == "" || artifactName == "") {
		findings = append(findings, errorFinding(field+".fan-out.source-artifact", FindingWorksetReceiptSource, "source-artifact requires both task_id and artifact"))
	}
	if fanOut.ModelBinding != "" && (!hasArtifact || hasSource || task.SideEffect != SideEffectNone) {
		findings = append(findings, errorFinding(field+".fan-out.model-binding", FindingWorksetReceiptSource, "model-binding requires a read-only task and an action-produced source-artifact"))
	}
	if fanOut.ModelBinding != "" && task.Action != nil {
		findings = append(findings, errorFinding(field+".action", FindingWorksetModelBindingConflict, "action conflicts with fan-out.model-binding; a workset model binding requires a read-only worker task without an action"))
	}
	if fanOut.ModelBinding != "" && task.Sidecar {
		findings = append(findings, errorFinding(field+".sidecar", FindingWorksetModelBindingConflict, "sidecar conflicts with fan-out.model-binding; a workset model binding requires a worker task that is not a sidecar"))
	}
	if hasArtifact && strings.TrimSpace(fanOut.SourceArtifact.Fact) != "" {
		findings = append(findings, errorFinding(field+".fan-out.source-artifact.fact", FindingWorksetReceiptSource, "source-artifact may reference an artifact only, not a fact"))
	}
	if strings.TrimSpace(fanOut.GoalTemplate) == "" {
		findings = append(findings, errorFinding(field+".fan-out.goal-template", FindingWorksetReceiptSource, "fan-out requires goal-template"))
	}
	// usesStructuredWorkset (fan_out.go) treats any source-artifact fan-out,
	// or a plain source with a .json extension, as the canonical structured
	// path. Every other extension (.tsv, no extension, etc.) falls through to
	// the legacy expandFanOutTask reader at runtime, so the deprecation
	// finding must match that same predicate instead of assuming ".tsv" is
	// the only legacy spelling.
	if hasSource && !hasArtifact && !strings.EqualFold(filepath.Ext(strings.TrimSpace(fanOut.Source)), ".json") {
		findings = append(findings, ContractFinding{
			Severity: FindingSeverityWarning,
			Code:     FindingLegacyFanOutDeprecated,
			Field:    field + ".fan-out.source",
			Message:  "path-based TSV fan-out is deprecated and retained for one release cycle; migrate to source-artifact",
			Hint:     "publish the manifest as an artifact and bind it with source-artifact",
		})
	}
	if strings.Contains(task.Verify, "{") || task.VerifySpec != nil && strings.Contains(task.VerifySpec.Command, "{") {
		findings = append(findings, errorFinding(field+".verify", FindingWorksetCommandBinding, "workset bindings must not be interpolated into verifier command strings"))
	}
	return findings
}

// validateStaticTaskReferences validates references that are declared in the
// team contract itself. These checks run while loading the team, before a
// coordinator or worker can create a TODO or call a provider.
func validateStaticTaskReferences(tasks []TaskDef) []ContractFinding {
	indexes := make(map[string][]int, len(tasks))
	var findings []ContractFinding
	for index, task := range tasks {
		if id := strings.TrimSpace(task.ID); id != "" {
			key := normalizeTaskReferenceID(id)
			indexes[key] = append(indexes[key], index)
		}
	}
	for id, positions := range indexes {
		if len(positions) > 1 {
			findings = append(findings, errorFinding("tasks", FindingWorksetReceiptSource, fmt.Sprintf("task ID %q is ambiguous at indexes %v", id, positions)))
		}
	}
	for index, task := range tasks {
		field := fmt.Sprintf("tasks[%d]", index)
		for refIndex, ref := range task.FactRefs {
			findings = append(findings, validateStaticFactRef(fmt.Sprintf("%s.fact-refs[%d]", field, refIndex), ref, index, indexes, false)...)
		}
		if task.FanOut != nil {
			ref := task.FanOut.SourceArtifact
			if strings.TrimSpace(ref.TaskID) != "" || strings.TrimSpace(ref.Artifact) != "" || strings.TrimSpace(ref.Fact) != "" {
				findings = append(findings, validateStaticFactRef(field+".fan-out.source-artifact", ref, index, indexes, true)...)
			}
		}
	}
	return findings
}

func validateStaticFactRef(field string, ref FactRef, consumerIndex int, indexes map[string][]int, artifactOnly bool) []ContractFinding {
	var findings []ContractFinding
	if !artifactOnly && strings.TrimSpace(ref.Name) == "" {
		findings = append(findings, errorFinding(field+".name", FindingWorksetReceiptSource, "fact reference requires name"))
	}
	taskID := strings.TrimSpace(ref.TaskID)
	artifact := strings.TrimSpace(ref.Artifact)
	fact := strings.TrimSpace(ref.Fact)
	if taskID == "" {
		findings = append(findings, errorFinding(field+".task-id", FindingWorksetReceiptSource, "fact reference requires task_id"))
	} else {
		positions := indexes[normalizeTaskReferenceID(taskID)]
		switch len(positions) {
		case 0:
			findings = append(findings, errorFinding(field+".task-id", FindingWorksetReceiptSource, fmt.Sprintf("task_id %q does not identify a declared task", taskID)))
		case 1:
			if positions[0] >= consumerIndex {
				findings = append(findings, errorFinding(field+".task-id", FindingWorksetReceiptSource, fmt.Sprintf("task_id %q must identify an earlier task", taskID)))
			}
		}
	}
	if artifactOnly {
		if artifact == "" {
			findings = append(findings, errorFinding(field+".artifact", FindingWorksetReceiptSource, "source-artifact requires artifact"))
		}
		if fact != "" {
			findings = append(findings, errorFinding(field+".fact", FindingWorksetReceiptSource, "source-artifact cannot name a fact"))
		}
		if strings.TrimSpace(ref.RuntimeOutput) != "" {
			findings = append(findings, errorFinding(field+".runtime_output", FindingWorksetReceiptSource, "source-artifact cannot name a runtime output"))
		}
		return findings
	}
	if factRefSelectorCount(ref) != 1 {
		findings = append(findings, errorFinding(field, FindingWorksetReceiptSource, "fact reference requires exactly one of fact or artifact or runtime_output"))
	}
	return findings
}

func validateActionTaskContract(field string, task TaskDef, session *TeamSession) []ContractFinding {
	if task.Action == nil {
		return nil
	}
	capability := normalizedName(task.Action.Capability)
	registered := session.ProviderRegistry != nil && session.ProviderRegistry.Has(capability)
	if !registered {
		for configured := range session.Config.ActionProviders {
			if normalizedName(configured) == capability {
				registered = true
				break
			}
		}
	}
	var findings []ContractFinding
	if !registered {
		findings = append(findings, errorFinding(field+".action.capability", FindingActionProviderMissing, fmt.Sprintf("action provider capability %q is not registered", task.Action.Capability)))
	}
	if nonReplayableSideEffect(task.SideEffect) && task.Recovery == RecoveryRetry {
		findings = append(findings, errorFinding(field+".action.recovery", FindingActionRecoveryConflict, "non-replayable action provider task cannot use retry recovery without reconciliation"))
	}
	return append(findings, validateMCPActionTask(field, task, session)...)
}

func validateWorksetVerificationContracts(session *TeamSession, fanOutTasks map[string]TaskDef) []ContractFinding {
	check := func(field string, spec VerificationSpec) []ContractFinding {
		normalized := NormalizeVerificationSpec(spec, "", "")
		if normalized.Type != VerifyWorksetComplete {
			return nil
		}
		source := strings.TrimSpace(normalized.WorksetSourceTask)
		producer, ok := fanOutTasks[normalizeTaskReferenceID(source)]
		if !ok {
			return []ContractFinding{errorFinding(field+".source-task", FindingWorksetReceiptSource, fmt.Sprintf("workset_complete source-task %q does not identify a fan-out task", source))}
		}
		if normalized.WorksetRequireVerified && producer.VerifySpec == nil && strings.TrimSpace(producer.Verify) == "" {
			return []ContractFinding{errorFinding(field, FindingWorksetChildVerify, fmt.Sprintf("fan-out task %q must declare child verification when require-all-verified is enabled", source))}
		}
		return nil
	}
	var findings []ContractFinding
	for index, task := range session.ContractTasks {
		if task.VerifySpec != nil {
			findings = append(findings, check(fmt.Sprintf("tasks[%d].verify-spec", index), *task.VerifySpec)...)
		}
	}
	if spec := session.Config.AcceptanceSpec; spec != nil {
		for index, verification := range spec.Verifications {
			findings = append(findings, check(fmt.Sprintf("acceptance.verifications[%d]", index), verification)...)
		}
		for index, criterion := range spec.Criteria {
			findings = append(findings, check(fmt.Sprintf("acceptance.criteria[%d]", index), criterion.Verify)...)
		}
	}
	return findings
}

func validateUnattendedWorksetContract(session *TeamSession) []ContractFinding {
	var findings []ContractFinding
	if session.Config.MaxWallClock <= 0 && session.Config.MaxTotalTokens <= 0 {
		findings = append(findings, errorFinding("unattended", FindingUnattendedWorksetBudget, "unattended workset execution requires max-duration or max-total-tokens"))
	}
	blockingAcceptance := session.Config.AcceptanceMode != string(AcceptanceAdvisory) && strings.TrimSpace(session.Config.Acceptance) != ""
	if session.Config.AcceptanceSpec != nil && AcceptanceSpecHasChecks(*session.Config.AcceptanceSpec) && session.Config.AcceptanceSpec.Mode != string(AcceptanceAdvisory) {
		blockingAcceptance = true
	}
	if !blockingAcceptance {
		findings = append(findings, errorFinding("unattended.acceptance", FindingUnattendedAcceptance, "unattended workset execution requires a non-empty blocking acceptance contract"))
	}
	return findings
}

// LintEffectiveTeamContracts checks requirements against the resolved runtime
// policy. Static findings are produced separately by ValidateTeamPolicyContracts.
func LintEffectiveTeamContracts(session *TeamSession, ctx EffectiveTeamContractContext) []ContractFinding {
	if session == nil {
		return nil
	}
	var findings []ContractFinding
	forceMCP, noNet, unattended := ctx.ForceMCP, ctx.NoNet, ctx.Unattended
	if !ctx.Resolved {
		forceMCP = forceMCP || session.Config.ForceMCP
		noNet = noNet || session.Config.NoNet
		unattended = unattended || session.Config.Unattended
	}
	findings = append(findings, lintEffectiveRequirements("requires", session.Config.Requirements, nil, unattended, noNet, ctx.PlanFirst, forceMCP, ctx)...)
	for _, def := range reachableWorkers(session) {
		field := fmt.Sprintf("agents.%s.requires", normalizedName(def.Name))
		findings = append(findings, lintEffectiveRequirements(field, def.Requirements, def, unattended, noNet || def.NoNet, ctx.PlanFirst, forceMCP || def.ForceMCP, ctx)...)
	}
	return findings
}

func validateDelegationReferences(session *TeamSession) []ContractFinding {
	policy := session.Config.Delegation
	var findings []ContractFinding
	allowed := make(map[string]bool)
	for index, name := range policy.AllowedWorkers {
		key := normalizedName(name)
		field := fmt.Sprintf("delegation.allowed-workers[%d]", index)
		findings = append(findings, validateWorkerReference(session, field, name)...)
		if key != "" {
			if allowed[key] {
				findings = append(findings, errorFinding(field, FindingRequirementInvalid, fmt.Sprintf("worker %q is listed more than once", name)))
			}
			allowed[key] = true
		}
	}
	if plan := policy.PlanDispatch; plan != nil {
		roles := []struct{ field, name string }{{"parser", plan.Parser}, {"executor", plan.Executor}, {"verifier", plan.Verifier}}
		for _, role := range roles {
			field := "delegation.plan-dispatch." + role.field
			findings = append(findings, validateWorkerReference(session, field, role.name)...)
			if len(allowed) > 0 && !allowed[role.name] {
				findings = append(findings, errorFinding(field, FindingDelegationWorkerDenied, fmt.Sprintf("plan worker %q is excluded by delegation.allowed-workers", role.name)))
			}
		}
	}
	seenInitial := make(map[string]bool)
	for index, name := range policy.InitialBatch {
		key := normalizedName(name)
		field := fmt.Sprintf("delegation.initial-batch.agents[%d]", index)
		findings = append(findings, validateWorkerReference(session, field, name)...)
		if seenInitial[key] && key != "" {
			findings = append(findings, errorFinding(field, FindingRequirementInvalid, fmt.Sprintf("worker %q appears more than once in the initial batch", name)))
		}
		seenInitial[key] = true
		if len(allowed) > 0 && key != "" && !allowed[key] {
			findings = append(findings, errorFinding(field, FindingDelegationWorkerDenied, fmt.Sprintf("initial worker %q is excluded by delegation.allowed-workers", name)))
		}
	}
	for index, name := range policy.NoRedispatchAfterSuccess {
		field := fmt.Sprintf("delegation.no-redispatch-after-success[%d]", index)
		findings = append(findings, validateWorkerReference(session, field, name)...)
	}
	for index, name := range policy.RequireTaskContract {
		field := fmt.Sprintf("delegation.require-task-contract[%d]", index)
		findings = append(findings, validateWorkerReference(session, field, name)...)
	}
	for index, name := range policy.ShareRequestWith {
		field := fmt.Sprintf("delegation.share-request-with[%d]", index)
		findings = append(findings, validateWorkerReference(session, field, name)...)
	}
	return findings
}

func validateWorkerReference(session *TeamSession, field, name string) []ContractFinding {
	key := normalizedName(name)
	if key == "" {
		return []ContractFinding{errorFinding(field, FindingDelegationWorkerUnknown, "worker name must not be empty")}
	}
	def := session.Agents[key]
	if def == nil {
		return []ContractFinding{errorFinding(field, FindingDelegationWorkerUnknown, fmt.Sprintf("worker %q is not defined by this team", name))}
	}
	if role := normalizedName(def.Role); role == "coordinator" || role == "orchestrator" {
		return []ContractFinding{errorFinding(field, FindingDelegationWorkerRole, fmt.Sprintf("agent %q has role %q and cannot be delegated as a worker", name, def.Role))}
	}
	return nil
}

func validateToolPolicy(allowed, denied []string) []ContractFinding {
	allowedSet := normalizedSet(allowed)
	var findings []ContractFinding
	for index, name := range allowed {
		if isLegacyMemoryMutationTool(strings.TrimSpace(name)) {
			findings = append(findings, ContractFinding{
				Severity: FindingSeverityWarning, Code: FindingDeprecatedMemoryTool,
				Field:   fmt.Sprintf("tools.allowed[%d]", index),
				Message: fmt.Sprintf("tool %q is a deprecated explicit compatibility alias; typed task results are the supported memory input", name),
			})
		}
	}
	for index, name := range denied {
		key := normalizedName(name)
		if key != "" && allowedSet[key] {
			findings = append(findings, errorFinding(fmt.Sprintf("tools.denied[%d]", index), FindingToolPolicyConflict, fmt.Sprintf("tool %q is both allowed and denied", name)))
		}
	}
	return findings
}

func validateRequirements(field string, req agent.ContractRequirements) []ContractFinding {
	var findings []ContractFinding
	groups := []struct {
		label  string
		values []string
	}{{"tools", req.Tools}, {"environment", req.Environment}, {"paths", req.Paths}}
	for _, group := range groups {
		seen := make(map[string]bool)
		for index, value := range group.values {
			key := normalizedName(value)
			entryField := fmt.Sprintf("%s.%s[%d]", field, group.label, index)
			if key == "" {
				findings = append(findings, errorFinding(entryField, FindingRequirementInvalid, "requirement must not be empty"))
			} else if seen[key] {
				findings = append(findings, errorFinding(entryField, FindingRequirementInvalid, fmt.Sprintf("requirement %q is duplicated", value)))
			}
			seen[key] = true
		}
	}
	return findings
}

func validateRequiredTools(field string, required []string, def *agent.AgentDef, cfg agent.TeamConfig) []ContractFinding {
	denied := normalizedSet(cfg.ToolsDenied)
	declared, unconstrained := declaredWorkerTools(def)
	var findings []ContractFinding
	for index, name := range required {
		key := normalizedName(name)
		entryField := fmt.Sprintf("%s.tools[%d]", field, index)
		if denied[key] {
			findings = append(findings, errorFinding(entryField, FindingRequiredToolDenied, fmt.Sprintf("required tool %q is denied by team policy", name)))
		} else if !unconstrained && !declared[key] {
			findings = append(findings, errorFinding(entryField, FindingRequiredToolUnavailable, fmt.Sprintf("required tool %q is not declared by worker %q", name, def.Name)))
		}
	}
	return findings
}

func validateTeamRequiredTools(required []string, workers []*agent.AgentDef, cfg agent.TeamConfig) []ContractFinding {
	denied := normalizedSet(cfg.ToolsDenied)
	var findings []ContractFinding
	for index, name := range required {
		key := normalizedName(name)
		field := fmt.Sprintf("requires.tools[%d]", index)
		if denied[key] {
			findings = append(findings, errorFinding(field, FindingRequiredToolDenied, fmt.Sprintf("required team tool %q is denied by team policy", name)))
			continue
		}
		available := false
		for _, def := range workers {
			declared, unconstrained := declaredWorkerTools(def)
			if unconstrained || declared[key] {
				available = true
				break
			}
		}
		if !available {
			findings = append(findings, errorFinding(field, FindingRequiredToolUnavailable, fmt.Sprintf("required team tool %q is unavailable to every reachable worker", name)))
		}
	}
	return findings
}

func lintEffectiveRequirements(field string, req agent.ContractRequirements, def *agent.AgentDef, unattended, noNet bool, planFirst *bool, forceMCP bool, ctx EffectiveTeamContractContext) []ContractFinding {
	var findings []ContractFinding
	if req.Interactive && unattended {
		findings = append(findings, errorFinding(field+".interactive", FindingInteractiveUnattended, "interactive execution is required but the effective run is unattended"))
	}
	if req.Network && noNet {
		findings = append(findings, errorFinding(field+".network", FindingNetworkDisabled, "network access is required but no-net is enabled"))
	}
	if req.PlanFirst && planFirst != nil && !*planFirst {
		findings = append(findings, errorFinding(field+".plan-first", FindingPlanFirstRequired, "plan-first execution is required but is not enabled"))
	}
	if forceMCP {
		for index, name := range req.Tools {
			if tools.ForceMCPBlockedTools[normalizedName(name)] {
				findings = append(findings, errorFinding(fmt.Sprintf("%s.tools[%d]", field, index), FindingRequiredToolDenied, fmt.Sprintf("required tool %q is disabled by force-mcp", name)))
			}
		}
	}
	if ctx.EnvironmentLookup != nil {
		for index, name := range req.Environment {
			if value, ok := ctx.EnvironmentLookup(strings.TrimSpace(name)); !ok || value == "" {
				findings = append(findings, errorFinding(fmt.Sprintf("%s.environment[%d]", field, index), FindingRequiredEnvMissing, fmt.Sprintf("required environment variable %q is not set", name)))
			}
		}
	}
	if len(ctx.AllowedPaths) > 0 {
		for index, path := range req.Paths {
			if !pathCoveredByRoots(path, ctx.AllowedPaths) {
				owner := "team"
				if def != nil {
					owner = fmt.Sprintf("worker %q", def.Name)
				}
				findings = append(findings, errorFinding(fmt.Sprintf("%s.paths[%d]", field, index), FindingRequiredPathDenied, fmt.Sprintf("required path %q for %s is outside the effective allowed paths", path, owner)))
			}
		}
	}
	return findings
}

func reachableWorkers(session *TeamSession) []*agent.AgentDef {
	byName := make(map[string]*agent.AgentDef)
	if len(session.Config.Delegation.AllowedWorkers) > 0 {
		for _, allowedName := range session.Config.Delegation.AllowedWorkers {
			def := session.Agents[normalizedName(allowedName)]
			if def == nil {
				continue
			}
			role := normalizedName(def.Role)
			if role != "coordinator" && role != "orchestrator" {
				byName[normalizedName(def.Name)] = def
			}
		}
	} else {
		for _, def := range session.Agents {
			if def == nil {
				continue
			}
			role := normalizedName(def.Role)
			if role != "coordinator" && role != "orchestrator" {
				byName[normalizedName(def.Name)] = def
			}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]*agent.AgentDef, 0, len(names))
	for _, name := range names {
		result = append(result, byName[name])
	}
	return result
}

func declaredWorkerTools(def *agent.AgentDef) (map[string]bool, bool) {
	if def == nil || strings.TrimSpace(def.Tools) == "" || strings.EqualFold(strings.TrimSpace(def.Tools), "all") {
		return nil, true
	}
	declared := normalizedSet(strings.Split(def.Tools, ","))
	declared["submit_result"] = true
	for name := range def.MCPTools {
		declared[normalizedName(name)] = true
	}
	return declared, false
}

func pathCoveredByRoots(path string, roots []string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for _, root := range roots {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(absRoot, absPath)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func normalizedSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		if key := normalizedName(value); key != "" {
			set[key] = true
		}
	}
	return set
}

func normalizedName(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

func errorFinding(field, code, message string) ContractFinding {
	return ContractFinding{Severity: FindingSeverityError, Code: code, Field: field, Message: message}
}
