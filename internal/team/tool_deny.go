package team

import (
	"context"
	"slices"
	"strings"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

var legacyMemoryMutationTools = map[string]bool{
	"stm_write":   true,
	"ltm_update":  true,
	"memory_save": true,
}

// coordinatorOnlyWorkerTools are orchestration capabilities, including retired
// names that must not be reintroduced through a custom tool. They are never
// part of an ordinary worker's model-visible surface. Keeping this boundary in
// team runtime (rather than in a team definition) also protects dynamically
// loaded and direct-invocation workers.
var coordinatorOnlyWorkerTools = map[string]bool{
	"agent":          true,
	"request_agent":  true,
	"finish":         true,
	"approve_plan":   true,
	"modify_plan":    true,
	"reject_plan":    true,
	"team_info":      true,
	"reconcile_task": true,
	"save_skill":     true,
}

func isCoordinatorOnlyWorkerTool(name string) bool {
	return coordinatorOnlyWorkerTools[strings.TrimSpace(name)]
}

func isLegacyMemoryMutationTool(name string) bool {
	return legacyMemoryMutationTools[strings.TrimSpace(name)]
}

func isOllamaWebTool(name string) bool {
	return name == "web_search" || name == "web_fetch"
}

// explicitlyDeclaresTool accepts only an exact comma-separated literal.
// Empty and "all" deliberately do not grant deprecated mutation authority.
func explicitlyDeclaresTool(raw, want string) bool {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "all" {
		return false
	}
	for _, name := range strings.Split(raw, ",") {
		if strings.TrimSpace(name) == want {
			return true
		}
	}
	return false
}

func (c *Coordinator) legacyMemoryToolGranted(def *agent.AgentDef, name string) bool {
	if !isLegacyMemoryMutationTool(name) || c == nil || c.session == nil || c.toolDeniedByTeam(name) {
		return false
	}
	for _, allowed := range c.session.Config.ToolsAllowed {
		if strings.TrimSpace(allowed) == name {
			return true
		}
	}
	return def != nil && explicitlyDeclaresTool(def.Tools, name)
}

func (c *Coordinator) filterLegacyMemoryMutationTools(def *agent.AgentDef, candidate []fantasy.AgentTool) []fantasy.AgentTool {
	filtered := make([]fantasy.AgentTool, 0, len(candidate))
	seen := make(map[string]bool, len(candidate))
	for _, tool := range candidate {
		if tool == nil {
			continue
		}
		name := tool.Info().Name
		if name == recallObservationToolName && (def == nil || !explicitlyDeclaresTool(def.Tools, name)) {
			continue
		}
		if recall, ok := tool.(*recallObservationTool); ok {
			// Isolated model leaves share the core registry, but historical
			// reads must use that leaf's task projection and transcript.
			copyTool := *recall
			copyTool.coordinator = c
			tool = &copyTool
		}
		if isLegacyMemoryMutationTool(name) && !c.legacyMemoryToolGranted(def, name) {
			continue
		}
		seen[name] = true
		filtered = append(filtered, tool)
	}
	// A team-level literal grant applies to every worker even when an agent's
	// own list is constrained. Registration stays global; exposure is decided
	// here per invocation.
	if c != nil {
		for _, tool := range c.coreTools {
			if tool == nil {
				continue
			}
			name := tool.Info().Name
			if !seen[name] && isLegacyMemoryMutationTool(name) && c.legacyMemoryToolGranted(def, name) {
				seen[name] = true
				filtered = append(filtered, tool)
			}
		}
	}
	return filtered
}

// selectWorkerTools is the single worker-facing tool boundary. Team-level
// denials take precedence over both agent frontmatter and alwaysIncludeTools,
// so a collaboration/memory convenience cannot bypass a read-only contract.
func (c *Coordinator) selectWorkerTools(def *agent.AgentDef) []fantasy.AgentTool {
	if def == nil {
		return nil
	}
	return c.filterCoordinatorOnlyWorkerTools(c.filterDeniedWorkerTools(c.filterLegacyMemoryMutationTools(def, agent.SelectTools(c.coreTools, def.Tools))))
}

// selectWorkerToolsForTask applies the team-wide deny list and the phase
// gate. A tool explicitly granted by a goal-selected static template is
// exempt from the phase gate only; a ToolsDenied entry always wins. The caller
// must pass the runtime-assigned contract ID: an arbitrary task execution
// object is never enough to earn a grant.
func (c *Coordinator) selectWorkerToolsForTask(def *agent.AgentDef, task TaskDef) []fantasy.AgentTool {
	if def == nil {
		return nil
	}
	candidate := filterImplicitArtifactPolicyDeniedTools(def, agent.SelectTools(c.coreTools, def.Tools), task.WorksetBinding != nil, readOnlyProjectSideEffect(c.effectiveSideEffect(task)))
	if !workerMemoryPhaseAllowed(task.Phase) {
		candidate = slices.DeleteFunc(candidate, func(tool fantasy.AgentTool) bool {
			return tool != nil && tool.Info().Name == "memory_query"
		})
	}
	return c.filterCoordinatorOnlyWorkerTools(c.filterDeniedWorkerToolsWithGrants(c.filterLegacyMemoryMutationTools(def, candidate), c.taskToolGrants(def, task)))
}

func (c *Coordinator) filterCoordinatorOnlyWorkerTools(candidate []fantasy.AgentTool) []fantasy.AgentTool {
	filtered := make([]fantasy.AgentTool, 0, len(candidate))
	for _, tool := range candidate {
		if tool == nil || isCoordinatorOnlyWorkerTool(tool.Info().Name) {
			continue
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

// workerArtifactPathPolicy is the artifact policy a worker attempt runs
// under. A workset-bound task may use only tools that enforce artifact paths;
// an unbound task keeps built-in tools and the shell tools its agent declares,
// and other external tools are refused. Tool selection filters with this same
// policy so the two cannot drift apart.
func workerArtifactPathPolicy(def *agent.AgentDef, bound bool, blockedPaths []string) tools.ArtifactPathPolicy {
	return tools.ArtifactPathPolicy{
		BlockedPaths:                 blockedPaths,
		FailClosedForUnsupported:     bound,
		DenyUnsupportedDeclaredTools: !bound,
		DeclaredShellTools:           declaredShellTools(def),
	}
}

// filterImplicitArtifactPolicyDeniedTools removes only convenience tools that
// SelectTools injected implicitly and that the artifact or readonly policy
// would refuse on every call. Explicitly declared tools remain in the surface
// so the fail-closed preflight or the call reports the contract error instead
// of silently changing the worker's declared capability.
//
// In particular, scoped memory_query can pass an unbound artifact policy but
// is still rejected by side_effect:none. Selection and the frozen static
// ceiling apply the same intersection as the call-time policy gate.
func filterImplicitArtifactPolicyDeniedTools(def *agent.AgentDef, candidate []fantasy.AgentTool, bound, readOnly bool) []fantasy.AgentTool {
	if def == nil {
		return candidate
	}
	policyCtx := context.WithValue(context.Background(), tools.ArtifactPathPolicyKey, workerArtifactPathPolicy(def, bound, nil))
	filtered := make([]fantasy.AgentTool, 0, len(candidate))
	for _, tool := range candidate {
		if tool == nil || !agent.IsAlwaysIncludedTool(tool.Info().Name) || agentDeclaresToolOrAlias(def.Tools, tool.Info().Name) {
			filtered = append(filtered, tool)
			continue
		}
		if readOnly && readOnlyToolMutation(tool.Info().Name, "") {
			continue
		}
		if artifactScopeToolDenial(policyCtx, tool.Info().Name, tool) == "" {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func agentDeclaresToolOrAlias(raw, name string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "all" {
		// SelectTools treats both forms as an explicit request for the full
		// surface, so incompatible tools must remain visible for fail-closed
		// diagnostics at a bound boundary.
		return true
	}
	for _, declared := range strings.Split(raw, ",") {
		declared = strings.TrimSpace(declared)
		if declared == name || (declared == "read" && name == "view") || (declared == "find" && name == "glob") {
			return true
		}
	}
	return false
}

// taskToolGrants returns only capabilities authorized by a trusted static task
// contract. Workflow phases normally hide execution tools outside EXECUTE;
// a bounded contract such as a PREPARE inventory may explicitly require bash
// to produce a run-scoped artifact. The coordinator cannot forge this grant:
// the contract ID and agent must match the loaded team definition, and the
// granted names come from that definition rather than model-authored input.
func (c *Coordinator) taskToolGrants(def *agent.AgentDef, task TaskDef) map[string]bool {
	grants := make(map[string]bool)
	if c == nil || c.session == nil || strings.TrimSpace(task.ContractID) == "" {
		return grants
	}
	for _, contract := range c.session.ContractTasks {
		if contract.ID != task.ContractID || !strings.EqualFold(strings.TrimSpace(contract.Agent), strings.TrimSpace(task.Agent)) {
			continue
		}
		// Only a loaded, agent-bound static contract may grant a capability
		// during PREPARE/AUDIT/VERIFY. A model-authored ContractID or template
		// grant is otherwise just untrusted task input and must not bypass the
		// phase gate.
		for _, name := range contract.Execution.TemplateToolGrants {
			name = strings.TrimSpace(name)
			if name != "" && agentDeclaresTool(def, name) {
				grants[name] = true
			}
		}
		break
	}
	return grants
}

// boundedWorkflowBashCommand returns the sole bash command a static workflow
// contract may run while the workflow's write isolation is active. A workflow
// write scope is deliberately insufficient: the command must be a canonical
// input at exactly one bash slot in a loaded, hash-verified contract that also
// grants bash. This keeps arbitrary worker/authored shell input out of the
// exception and leaves all source writes outside the runtime workspace denied.
func (c *Coordinator) boundedWorkflowBashCommand(task TaskDef) string {
	if c == nil || c.session == nil || c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() || strings.TrimSpace(task.ContractID) == "" || strings.TrimSpace(task.ContractHash) == "" {
		return ""
	}
	for _, contract := range c.session.ContractTasks {
		if contract.ID != task.ContractID || !strings.EqualFold(strings.TrimSpace(contract.Agent), strings.TrimSpace(task.Agent)) {
			continue
		}
		expectedHash, err := effectiveContractHash(task.ContractID, strings.ToLower(strings.TrimSpace(contract.Agent)), contract.Execution, contract.OutputMode, contract.SideEffect, contract.Recovery, contract.MaxRetries, contract.Action, contract.FanOut, contract.Optional, contract)
		if err != nil || task.ContractHash != expectedHash || !slices.Contains(contract.Execution.TemplateToolGrants, "bash") {
			return ""
		}
		sequence := contract.Execution.ToolSequence
		inputs := contract.Execution.ToolInputSequence
		canonical := contract.Execution.ToolInputCanonicalSequence
		if len(inputs) != len(sequence) || len(canonical) != len(sequence) {
			return ""
		}
		command := ""
		for i, tool := range sequence {
			if tool != "bash" {
				continue
			}
			value, ok := inputs[i]["command"].(string)
			if !ok || strings.TrimSpace(value) == "" || !canonical[i] || command != "" {
				return ""
			}
			command = value
		}
		return command
	}
	return ""
}

func agentDeclaresTool(def *agent.AgentDef, want string) bool {
	for _, name := range strings.Split(def.Tools, ",") {
		if strings.TrimSpace(name) == want {
			return true
		}
	}
	return false
}

// filterDeniedWorkerTools removes denied tools before they reach a worker
// model. Result-protocol tools are appended by the caller after this filter so
// a team cannot accidentally remove the only terminal reporting mechanism.
func (c *Coordinator) filterDeniedWorkerTools(candidate []fantasy.AgentTool) []fantasy.AgentTool {
	return c.filterDeniedWorkerToolsWithGrants(candidate, nil)
}

func (c *Coordinator) filterDeniedWorkerToolsWithGrants(candidate []fantasy.AgentTool, grants map[string]bool) []fantasy.AgentTool {
	return c.filterTeamDeniedWorkerTools(candidate, grants, true)
}

// filterTeamDeniedWorkerTools removes ToolsDenied entries and, when
// phaseGate is set, execution-capability tools outside EXECUTE that no grant
// exempts.
func (c *Coordinator) filterTeamDeniedWorkerTools(candidate []fantasy.AgentTool, grants map[string]bool, phaseGate bool) []fantasy.AgentTool {
	if c == nil || c.session == nil {
		return candidate
	}
	denied := make(map[string]bool, len(c.session.Config.ToolsDenied))
	for _, name := range c.session.Config.ToolsDenied {
		if name = strings.TrimSpace(name); name != "" {
			denied[name] = true
		}
	}

	filtered := make([]fantasy.AgentTool, 0, len(candidate))
	for _, tool := range candidate {
		if tool == nil {
			continue
		}
		name := tool.Info().Name
		if denied[name] {
			continue
		}
		if c.restrictedSSH != nil && isRestrictedSSHConflictingTool(name, c.restrictedSSH.OperatorPolicy.DeniedTools) {
			continue
		}
		if phaseGate && c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() && c.phaseWorkflow.State() != PhaseExecute {
			if executionCapabilityTools[name] && !grants[name] {
				continue
			}
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

func (c *Coordinator) filterDeniedToolNamesWithGrants(candidate []string, grants map[string]bool) []string {
	if c == nil || c.session == nil {
		return candidate
	}
	denied := make(map[string]bool, len(c.session.Config.ToolsDenied))
	for _, name := range c.session.Config.ToolsDenied {
		if name = strings.TrimSpace(name); name != "" {
			denied[name] = true
		}
	}

	filtered := make([]string, 0, len(candidate))
	for _, name := range candidate {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if denied[name] {
			continue
		}
		if c.restrictedSSH != nil && isRestrictedSSHConflictingTool(name, c.restrictedSSH.OperatorPolicy.DeniedTools) {
			continue
		}
		if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() && c.phaseWorkflow.State() != PhaseExecute {
			if executionCapabilityTools[name] && !grants[name] {
				continue
			}
		}
		filtered = append(filtered, name)
	}
	return filtered
}

// filterDeniedCoordinatorTools applies the same team-level deny boundary to
// the orchestrator as to workers. Memory/collaboration conveniences are
// otherwise injected by buildOrchestratorTools after the worker filter and
// can bypass a read-only or no-memory team contract during wrap-up.
func (c *Coordinator) filterDeniedCoordinatorTools(candidate []fantasy.AgentTool) []fantasy.AgentTool {
	if c == nil || c.session == nil {
		return candidate
	}
	denied := make(map[string]bool, len(c.session.Config.ToolsDenied))
	for _, name := range c.session.Config.ToolsDenied {
		if name = strings.TrimSpace(name); name != "" {
			denied[name] = true
		}
	}

	filtered := make([]fantasy.AgentTool, 0, len(candidate))
	for _, tool := range candidate {
		if tool == nil {
			continue
		}
		name := tool.Info().Name
		if name == recallObservationToolName {
			continue // Historical source access is worker-scoped.
		}
		if denied[name] {
			continue
		}
		if c.restrictedSSH != nil && isRestrictedSSHConflictingTool(name, c.restrictedSSH.OperatorPolicy.DeniedTools) {
			continue
		}
		if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() && c.phaseWorkflow.State() != PhaseExecute {
			if executionCapabilityTools[name] {
				continue
			}
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

func (c *Coordinator) coordinatorToolDenied(name string) bool {
	if c == nil || c.session == nil {
		return false
	}
	name = strings.TrimSpace(name)
	for _, denied := range c.session.Config.ToolsDenied {
		if strings.TrimSpace(denied) == name {
			return true
		}
	}

	if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() && c.phaseWorkflow.State() != PhaseExecute {
		if executionCapabilityTools[name] {
			return true
		}
	}

	return false
}

func (c *Coordinator) toolDeniedByTeam(name string) bool {
	if c == nil || c.session == nil {
		return false
	}
	for _, denied := range c.session.Config.ToolsDenied {
		if strings.TrimSpace(denied) == strings.TrimSpace(name) {
			return true
		}
	}
	return false
}

var executionCapabilityTools = map[string]bool{
	"bash":               true,
	"sudo":               true,
	"ssh":                true,
	"write":              true,
	"edit":               true,
	"multiedit":          true,
	"golang":             true,
	"scp":                true,
	"create_skill":       true,
	"wait_for":           true,
	"download":           true,
	"fetch":              true,
	"agentic_fetch":      true,
	"terminal":           true,
	"terminal_start":     true,
	"terminal_write":     true,
	"terminal_read":      true,
	"terminal_wait":      true,
	"terminal_close":     true,
	"terminal_list":      true,
	"terminal_reconcile": true,
}
