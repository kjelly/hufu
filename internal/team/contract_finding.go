package team

// ContractFinding is a single diagnostic produced by ValidateTaskContract or
// LintVerifier.  It is a pure data type; no I/O is performed when producing one.
type ContractFinding struct {
	// Severity is one of "error", "warning", "info".
	Severity string
	// Code is a machine-readable identifier, e.g. "verifier_not_asserting".
	Code string
	// Field identifies which task field triggered the finding (e.g. "verify",
	// "verify_spec", "execution", "timeout").
	Field string
	// Message is a human-readable explanation.
	Message string
	// Hint is an optional actionable suggestion.
	Hint string
}

// ContractPreflightResult is the outcome of a pre-dispatch contract preflight check.
type ContractPreflightResult struct {
	Valid       bool
	Findings    []ContractFinding
	Environment ExecutionEnvironment
}

// ExecutionEnvironment captures the environment snapshot taken during preflight.
type ExecutionEnvironment struct {
	WorkDir string
	Shell   string
}

// Severity constants for ContractFinding.
const (
	FindingSeverityError   = "error"
	FindingSeverityWarning = "warning"
	FindingSeverityInfo    = "info"
)

// Code constants for ContractFinding.
const (
	// FindingVerifierNotAsserting indicates a verifier whose structure guarantees
	// it can never fail, regardless of task outcome.
	// Refs: docs/archive/implementation-plans/generic-task-reliability.md §4.3
	FindingVerifierNotAsserting = "verifier_not_asserting"
	// FindingVerifierInvalid indicates a malformed typed verifier contract that
	// must fail closed before any worker is dispatched.
	FindingVerifierInvalid = "verifier_invalid"

	// FindingExecutableUnresolved indicates that one or more pipeline stage
	// executables could not be resolved via PATH or project-local lookup.
	// Refs: docs/archive/implementation-plans/generic-task-reliability.md §4.1
	FindingExecutableUnresolved = "executable_unresolved"

	// FindingAcceptanceVacuous indicates that an outcome-mode run carries an
	// empty acceptance contract, making run-level completion permanently
	// unachievable.
	// Refs: docs/archive/implementation-plans/generic-task-reliability.md §4.4
	FindingAcceptanceVacuous = "acceptance_vacuous"
	// FindingCompletionToolDenied reports an outcome team that has an
	// acceptance contract but removes the finish tool needed to evaluate it.
	FindingCompletionToolDenied    = "completion_tool_denied"
	FindingDelegationWorkerUnknown = "delegation_worker_unknown"
	FindingDelegationWorkerRole    = "delegation_worker_role_invalid"
	FindingDelegationWorkerDenied  = "delegation_worker_not_allowed"
	FindingToolPolicyConflict      = "tool_policy_conflict"
	FindingDeprecatedMemoryTool    = "deprecated_memory_tool"
	FindingRequiredToolDenied      = "required_tool_denied"
	FindingRequiredToolUnavailable = "required_tool_unavailable"
	FindingRequiredEnvMissing      = "required_environment_missing"
	FindingRequiredPathDenied      = "required_path_denied"
	FindingInteractiveUnattended   = "interactive_requirement_unattended"
	FindingNetworkDisabled         = "network_requirement_disabled"
	FindingPlanFirstRequired       = "plan_first_required"
	FindingRequirementInvalid      = "requirement_invalid"
	FindingWorksetSourceConflict   = "workset_source_conflict"
	FindingWorksetReceiptSource    = "workset_receipt_source_invalid"
	FindingWorksetChildVerify      = "workset_child_verification_missing"
	FindingActionProviderMissing   = "action_provider_missing"
	FindingActionRecoveryConflict  = "action_recovery_incompatible"
	FindingUnattendedWorksetBudget = "unattended_workset_budget_missing"
	FindingUnattendedAcceptance    = "unattended_workset_acceptance_missing"
	FindingWorksetCommandBinding   = "workset_binding_command_injection"
	FindingWorksetScopeAssertion   = "workset_scope_assertion_missing"
	FindingLegacyFanOutDeprecated  = "legacy_fanout_deprecated"
	// FindingContractSourceOrder reports a declared source dependency that can
	// never have an accepted result when its consumer is dispatched.
	FindingContractSourceOrder     = "contract_source_order_impossible"
	FindingDecisionEvidenceInvalid = "decision_evidence_invalid"

	// FindingWorksetModelBindingConflict reports a fan-out.model-binding task
	// that also sets a field the runtime rejects for workset model selection.
	FindingWorksetModelBindingConflict = "workset_model_binding_conflict"

	// Action catalog codes. See docs/reference/action-providers.md.
	FindingActionCatalogIDInvalid               = "action_catalog_id_invalid"
	FindingActionCatalogEntryInvalid            = "action_catalog_entry_invalid"
	FindingActionCatalogSideEffectUnsupported   = "action_catalog_side_effect_unsupported"
	FindingActionCatalogRecoveryInvalid         = "action_catalog_recovery_invalid"
	FindingActionCatalogRecoveryRequired        = "action_catalog_recovery_required"
	FindingActionCatalogInputSchemaInvalid      = "action_catalog_input_schema_invalid"
	FindingActionCatalogOutputSchemaInvalid     = "action_catalog_output_schema_invalid"
	FindingActionCatalogAgentUnknown            = "action_catalog_agent_unknown"
	FindingActionCatalogAgentUnreachable        = "action_catalog_agent_unreachable"
	FindingActionCatalogAgentUnsupported        = "action_catalog_agent_unsupported"
	FindingActionCatalogAccessInvalid           = "action_catalog_access_invalid"
	FindingActionCatalogProposerUnreachable     = "action_catalog_proposer_unreachable"
	FindingActionCatalogInvocationInvalid       = "action_catalog_invocation_invalid"
	FindingActionCatalogPhaseUnreachable        = "action_catalog_phase_unreachable"
	FindingActionCatalogToolSequenceUnsupported = "action_catalog_tool_sequence_unsupported"
	// MCP-backed action provider codes. See docs/reference/action-providers.md.
	FindingMCPActionSideEffectUnsupported = "mcp_action_side_effect_unsupported"
	FindingMCPActionPayloadInvalid        = "mcp_action_payload_invalid"
	FindingMCPActionResolverUnsupported   = "mcp_action_resolver_unsupported"
	FindingMCPActionToolReserved          = "mcp_action_tool_reserved"
	// FindingUnsupportedSchemaVersion reports a readable manifest envelope
	// whose apiVersion is not supported by this build.
	FindingUnsupportedSchemaVersion = "unsupported_schema_version"
	// FindingDuplicateAgent reports two authored files that claim the same
	// normalized file alias or agent identity.
	FindingDuplicateAgent = "duplicate_agent"
	// FindingMissingCoordinator reports a team with no authored coordinator.
	FindingMissingCoordinator = "missing_coordinator"
	// FindingMultipleCoordinators reports more than one authored coordinator.
	FindingMultipleCoordinators = "multiple_coordinators"
	// Prompt/tool drift codes are emitted only for the explicit directive
	// grammar documented by team lint; ordinary prose is never inferred.
	FindingPromptUnknownTool    = "prompt_unknown_tool"
	FindingPromptDeniedTool     = "prompt_denied_tool"
	FindingPromptToolNotGranted = "prompt_tool_not_granted"
	FindingDeclaredToolMissing  = "declared_tool_missing"
	FindingMCPToolMissing       = "mcp_tool_missing"
	FindingMCPToolUnknown       = "mcp_tool_unknown"
	FindingPromptUnknownSkill   = "prompt_unknown_skill"
	FindingRequiredSkillMissing = "required_skill_missing"
	FindingSkillNotAvailable    = "skill_not_available_to_agent"
	// Runtime-semantic lint codes apply resolved profile, recovery, verifier,
	// resource, and deadline policy without executing any external action.
	FindingSideEffectRetryWithoutReconcile  = "side_effect_retry_without_reconcile"
	FindingStrictTaskWithoutTypedResult     = "strict_task_without_typed_result"
	FindingAcceptanceMissingUnattended      = "acceptance_missing_for_unattended"
	FindingVerifierMissing                  = "verifier_missing"
	FindingExecutionStepsVerifierMissing    = "execution_steps_verifier_missing"
	FindingResourceClaimConflict            = "resource_claim_conflict"
	FindingTimeoutImpossible                = "timeout_impossible"
	FindingInvariantVerificationMode        = "invariant_verification_mode_invalid"
	FindingInvariantVerificationCatalog     = "invariant_verification_catalog_missing"
	FindingInvariantVerificationPhase       = "invariant_verification_phase_invalid"
	FindingInvariantVerificationResult      = "invariant_verification_result_required"
	FindingInvariantVerificationTopology    = "invariant_verification_topology_unsupported"
	FindingInvariantVerificationOptional    = "invariant_verification_gate_optional"
	FindingInvariantVerificationUnavailable = "invariant_verification_feature_unavailable"

	// FindingDeadlineConflict indicates that a child deadline equals or exceeds
	// its parent deadline, leaving no room for result finalisation.
	// Refs: docs/archive/implementation-plans/generic-task-reliability.md §4.1
	FindingDeadlineConflict = "deadline_conflict"

	// FindingObservationMode indicates a verifier is in observation mode and
	// therefore cannot satisfy a requires_verification contract.
	FindingObservationMode = "observation_mode"
)
