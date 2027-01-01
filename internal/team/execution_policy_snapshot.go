package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/semantic"
)

// executionPolicySnapshotVersion is incremented only when the canonical
// fingerprint input changes. Full-view snapshots use version 5; selected
// dependency views use version 6. Explicit API protocol bindings use versions
// 7 and 8 respectively. Versions 3 and 4 remain read-compatible. The append-only compatibility materializer may
// replace a v3 snapshot with the current canonical version.
const (
	executionPolicyLegacySnapshotVersion   = 3
	executionPolicyPreviousSnapshotVersion = 4
	executionPolicySnapshotVersion         = 5
)

// ExecutionPolicySnapshot is the durable, secret-free execution admission
// record. It freezes all settings that can change scheduling, routing, or an
// external worker's execution world before the first task or provider call.
//
// Environment values are represented only by a presence bit and a SHA-256
// digest. The actual allowlisted child environment remains process-local and is
// never written to the session checkpoint or the event store.
type ExecutionPolicySnapshot struct {
	OperationPolicy           string                           `json:"operation_policy,omitempty"`
	OperationPolicyHash       string                           `json:"operation_policy_hash,omitempty"`
	Media                     *MediaPolicySnapshot             `json:"media,omitempty"`
	Version                   int                              `json:"version"`
	Launch                    *LaunchSettings                  `json:"launch,omitempty"`
	ResultRepairFallbackModel string                           `json:"result_repair_fallback_model,omitempty"`
	TeamMaxConcurrent         int                              `json:"team_max_concurrent"`
	DefaultLLMBackend         string                           `json:"default_llm_backend"`
	Backends                  []ExecutionBackendPolicySnapshot `json:"backends"`
	ModelRoutes               []ExecutionModelRouteSnapshot    `json:"model_routes"`
	// InputModelRoutes records the models an operator selected through
	// model-route run inputs. It is omitted when no such input was given.
	InputModelRoutes   []ExecutionInputModelRouteSnapshot `json:"input_model_routes,omitempty"`
	ExecutionWorlds    []ExecutionWorldPolicySnapshot     `json:"execution_worlds"`
	RunInputSchemaHash string                             `json:"run_input_schema_hash,omitempty"`
	RunInputPolicyHash string                             `json:"run_input_policy_hash,omitempty"`
	// ResultContracts pins every bound result contract schema. It is omitted
	// when a team declares none, so their ConfigurationHash is unchanged.
	ResultContracts  []ExecutionResultContractPolicySnapshot  `json:"result_contracts,omitempty"`
	ResultCollection *ExecutionResultCollectionPolicySnapshot `json:"result_collection,omitempty"`
	// StaticWorkflowHash pins opt-in named contract edges and their contracts.
	StaticWorkflowHash string `json:"static_workflow_hash,omitempty"`
	PlanDispatchHash   string `json:"plan_dispatch_hash,omitempty"`
	// ExecutionRoutes pins every worker's bound execution route by digest.
	// It is omitted when no worker binds a route.
	ExecutionRoutes []ExecutionRoutePolicySnapshot `json:"execution_routes,omitempty"`
	// ActionCatalogHash pins the team's action catalog, including each entry's
	// provider identity. It is omitted when a team declares no catalog.
	ActionCatalogHash string `json:"action_catalog_hash,omitempty"`
	// DecisionPrimitiveHash pins decision contracts, grants, transport, and
	// credential revisions without storing credentials or endpoint values.
	DecisionRuntimeHash   string `json:"decision_runtime_hash,omitempty"`
	DecisionPrimitiveHash string `json:"decision_primitive_hash,omitempty"`
	// ControlDecisionHash pins the transport, credential revision, and
	// thresholds of every active runtime control decision. It is omitted when
	// no point is active, so inactive legacy transport configuration does not affect resume.
	ControlDecisionHash string `json:"control_decision_hash,omitempty"`
	// SemanticRetrievalHash pins the effective semantic-retrieval settings
	// when the mode is active. Off and shadow never change selection, so
	// they are omitted and never affect resume.
	SemanticRetrievalHash string                       `json:"semantic_retrieval_hash,omitempty"`
	Belief                *ExecutionBeliefSnapshot     `json:"belief,omitempty"`
	DiagnosticLoop        *ExecutionDiagnosticSnapshot `json:"diagnostic_loop,omitempty"`
	// MCPActionProviders pins every MCP action provider's server, tool, and
	// bound descriptor. It is omitted when a team declares none.
	MCPActionProviders []ExecutionMCPActionProviderSnapshot `json:"mcp_action_providers,omitempty"`
	MCPWorkerPolicies  []ExecutionMCPWorkerPolicySnapshot   `json:"mcp_worker_policies,omitempty"`
	// ContextArtifacts pins the opt-in tool-result offload limits. It is
	// omitted when offload is disabled.
	ContextArtifacts *ExecutionContextArtifactPolicySnapshot `json:"context_artifacts,omitempty"`
	// ContextQuery is absent for legacy routing, preserving historical hashes.
	ContextQuery *ExecutionContextQueryPolicySnapshot `json:"context_query,omitempty"`
	// Cost pins explicit generation-price entries used by this team and the
	// effective team policy. It is omitted when neither is configured.
	Cost                      *cost.PolicySnapshot `json:"cost,omitempty"`
	DependencyResultViewsHash string               `json:"dependency_result_views_hash,omitempty"`
	ConfigurationHash         string               `json:"configuration_hash"`
}

// ExecutionBackendPolicySnapshot records one canonical backend limiter.
type ExecutionBackendPolicySnapshot struct {
	Backend       string `json:"backend"`
	Kind          string `json:"kind"`
	ProviderKey   string `json:"provider_key,omitempty"`
	MaxConcurrent int    `json:"max_concurrent"`
	// IdentityHash is a redacted digest of the backend configuration that
	// determines where or how work executes. It covers an LLM transport's
	// upstream/type/credential revision or a Codex app-server's launch and
	// protocol configuration without retaining raw endpoint, credential, or
	// command values in durable state.
	IdentityHash string                      `json:"identity_hash"`
	APIProtocol  agent.APIProtocolResolution `json:"api_protocol,omitzero"`
}

// ExecutionModelRouteSnapshot records the resolved target for every configured
// model that can be selected during the run, including auxiliary role models.
type ExecutionModelRouteSnapshot struct {
	Model       string `json:"model"`
	Backend     string `json:"backend"`
	ProviderKey string `json:"provider_key,omitempty"`
	// LegacyProvider is retained only to decode and verify v3 snapshots. New
	// v4 and newer writers leave it empty, so it is omitted from new state.
	LegacyProvider string                      `json:"legacy_provider,omitempty"`
	APIProtocol    agent.APIProtocolResolution `json:"api_protocol,omitzero"`
}

// ExecutionWorldPolicySnapshot records the execution-world and allowlisted
// child environment for one external backend without persisting raw values.
type ExecutionWorldPolicySnapshot struct {
	Backend                    string                                 `json:"backend"`
	ExecutionWorld             string                                 `json:"execution_world"`
	ProjectRootHash            string                                 `json:"project_root_hash"`
	CoordinatorNetworkDisabled bool                                   `json:"coordinator_network_disabled"`
	AgentNetworkPolicies       []ExecutionAgentNetworkPolicySnapshot  `json:"agent_network_policies,omitempty"`
	InheritEnv                 []ExecutionEnvironmentVariableSnapshot `json:"inherit_env,omitempty"`
}

// ExecutionAgentNetworkPolicySnapshot records the effective task-network
// boundary for a configured agent that can route to an external backend. It
// is deliberately an effective boolean: both coordinator-wide and
// agent-specific no-net settings are resolved before the first task.
type ExecutionAgentNetworkPolicySnapshot struct {
	Agent           string `json:"agent"`
	NetworkDisabled bool   `json:"network_disabled"`
}

// ExecutionEnvironmentVariableSnapshot is a redacted, deterministic record of
// one allowlisted environment variable. HOME and CODEX_HOME are represented by
// the same structure as every other inherited variable so changing either is an
// admission failure before another Codex process can start.
type ExecutionEnvironmentVariableSnapshot struct {
	Name      string `json:"name"`
	Present   bool   `json:"present"`
	ValueHash string `json:"value_hash,omitempty"`
}

// executionPolicyState combines the durable public snapshot with process-local
// values needed to launch an external backend. It is created once by
// NewCoordinator and never mutated; accessors return defensive copies.
type executionPolicyState struct {
	snapshot             *ExecutionPolicySnapshot
	backendByName        map[string]ExecutionBackendPolicySnapshot
	modelRouteByModel    map[string]ExecutionModelRouteSnapshot
	environmentByBackend map[string][]string
	codexWorldByBackend  map[string]executionPolicyCodexWorldState
}

// executionPolicyCodexWorldState retains the root path needed to run a child
// process without placing that path in durable state. Its digest is persisted
// in ExecutionWorldPolicySnapshot. Network policy is durable because it has no
// secret material, but is copied here so execution does not consult mutable
// coordinator or agent configuration after admission.
type executionPolicyCodexWorldState struct {
	projectRoot                string
	coordinatorNetworkDisabled bool
	networkDisabledByAgent     map[string]bool
}

// executionPolicyModelInput identifies a model at the configuration source
// that selects it. Bare model IDs are not globally unique routes: a worker's
// subagent-provider can deliberately send a bare ID to an external backend,
// while the same ID can be used by a coordinator-side LLM role. The hint is
// admission-only input and is resolved into the canonical route Backend; it
// is not written to new snapshots.
type executionPolicyModelInput struct {
	model       string
	backendHint string
}

func configuredCodexProviderConfigs(c *Coordinator) map[string]agent.SubagentProviderConfig {
	codexConfig := agent.SubagentProviderConfig{
		Type:           codexAppServerProviderType,
		Command:        []string{"codex", "app-server"},
		Protocol:       "app-server-v2",
		ExecutionWorld: localExecutionWorldName,
		InheritEnv:     []string{"PATH", "CODEX_HOME"},
		MaxConcurrent:  codexDefaultMaxConcurrent,
	}
	providers := map[string]agent.SubagentProviderConfig{
		codexSubagentProviderName: codexConfig,
	}
	if c == nil || c.session == nil {
		return providers
	}
	if configured, ok := c.session.Config.SubagentProviders[codexSubagentProviderName]; ok && configured.Type == codexAppServerProviderType {
		providers[codexSubagentProviderName] = mergeCodexBackendConfig(codexConfig, configured)
	}
	for name, cfg := range c.session.Config.SubagentProviders {
		if name == codexSubagentProviderName || execution.IsOllamaBackend(name) || cfg.Type != codexAppServerProviderType {
			continue
		}
		providers[execution.CanonicalTargetBackendName(name)] = enforceCodexBackendConcurrency(cfg)
	}
	return providers
}

func (c *Coordinator) executionPolicyModelInputs() []executionPolicyModelInput {
	if c == nil || c.session == nil {
		return nil
	}
	seen := make(map[string]struct{})
	inputs := make([]executionPolicyModelInput, 0)
	add := func(model, backendHint string) {
		model = strings.TrimSpace(model)
		backendHint = strings.TrimSpace(backendHint)
		if model == "" {
			return
		}
		key := model + "\x00" + backendHint
		if _, duplicate := seen[key]; duplicate {
			return
		}
		seen[key] = struct{}{}
		inputs = append(inputs, executionPolicyModelInput{model: model, backendHint: backendHint})
	}

	for _, def := range c.session.Agents {
		if def == nil {
			continue
		}
		backendHint := strings.TrimSpace(def.SubagentProvider)
		if backendHint == "" {
			backendHint = c.session.Config.SubagentProviderDefault
		}
		add(c.resolveAgentModel(def, ""), backendHint)
		for _, model := range def.ExtraModels {
			add(model, backendHint)
		}
		if route := c.executionRouteFor(def); route != nil {
			for _, candidate := range route.Candidates {
				add(candidate.String(), "")
			}
		}
	}

	for _, model := range c.modelList {
		add(model.ID, "")
	}
	add(c.sidecarModel, "")
	add(c.guardModel, "")
	add(c.judgeModel, "")
	add(c.planReviewerModel, "")
	add(c.session.Config.WorkerModel, "")
	add(c.session.Config.CoordinatorModel, "")
	add(c.session.Config.SidecarModel, "")
	add(c.session.Config.GuardModel, "")
	add(c.session.Config.JudgeModel, "")
	add(c.session.Config.PlanReviewerModel, "")
	add(c.session.Config.Generation.Model, "")
	for _, model := range c.session.DecisionSidecarModels() {
		add(model, "")
	}

	sort.Slice(inputs, func(i, j int) bool {
		if inputs[i].model != inputs[j].model {
			return inputs[i].model < inputs[j].model
		}
		return inputs[i].backendHint < inputs[j].backendHint
	})
	return inputs
}

func newExecutionPolicyState(c *Coordinator) (*executionPolicyState, error) {
	version := executionPolicySnapshotVersion
	if c != nil && c.session != nil {
		hash, err := dependencyResultViewsHash(c.session)
		if err != nil {
			return nil, err
		}
		if hash != "" {
			version = selectedDependencyPolicyVersion
		}
	}
	return newExecutionPolicyStateForVersion(c, explicitProtocolPolicyVersion(c, version))
}

func populateRunContractPolicySnapshot(snapshot *ExecutionPolicySnapshot, session *TeamSession) error {
	workflowHash, err := staticContractEdgesHash(session)
	if err != nil {
		return err
	}
	snapshot.StaticWorkflowHash = workflowHash
	if plan := session.Config.Delegation.PlanDispatch; plan != nil {
		raw, err := json.Marshal(plan)
		if err != nil {
			return fmt.Errorf("hash plan dispatch policy: %w", err)
		}
		snapshot.PlanDispatchHash = sha256HexBytes(raw)
	}
	if snapshot.Version >= executionPolicyPreviousSnapshotVersion && len(session.RunInputDefinitions) > 0 {
		schemaHash, err := RunInputSchemaHash(session.RunInputDefinitions)
		if err != nil {
			return fmt.Errorf("hash run input schema: %w", err)
		}
		snapshot.RunInputSchemaHash = schemaHash
		policyHash, err := executionRunInputPolicyHash(session)
		if err != nil {
			return err
		}
		snapshot.RunInputPolicyHash = policyHash
	}
	return nil
}

// newExecutionPolicyStateForVersion reconstructs the durable version for resume
// comparison. Production writers select the version through newExecutionPolicyState.
func newExecutionPolicyStateForVersion(c *Coordinator, version int) (*executionPolicyState, error) {
	if c == nil || c.session == nil || c.providerManager == nil {
		return nil, fmt.Errorf("execution policy snapshot requires an initialized coordinator")
	}
	if !supportedExecutionPolicySnapshotVersion(version) {
		return nil, fmt.Errorf("execution policy snapshot version %d is unsupported", version)
	}
	if version < explicitProtocolFullPolicyVersion && explicitProtocolPolicyVersion(c, executionPolicySnapshotVersion) != executionPolicySnapshotVersion {
		return nil, fmt.Errorf("historical execution policy cannot admit explicit API protocol configuration")
	}
	viewsHash, err := dependencyResultViewsHashForVersion(c.session, version)
	if err != nil {
		return nil, err
	}
	if err := c.session.Config.ContextRouting.Validate(); err != nil {
		return nil, err
	}
	defaultBackend := execution.OllamaBackendName
	if configured := execution.CanonicalTargetBackendName(c.session.Config.DefaultLLMBackend); configured != "" {
		defaultBackend = configured
	}
	snapshot := &ExecutionPolicySnapshot{
		Version:                   version,
		DependencyResultViewsHash: viewsHash,
		TeamMaxConcurrent:         c.maxConcurrent,
		ResultRepairFallbackModel: c.session.Config.ResultRepairFallbackModel,
		DefaultLLMBackend:         defaultBackend,
	}
	if err := freezeOperationPolicy(snapshot, c.session); err != nil {
		return nil, err
	}
	snapshot.Launch, err = captureLaunchSettings(c, version)
	if err != nil {
		return nil, err
	}
	runtimeHash, runtimeErr := c.session.decisionRuntimeFingerprint()
	if runtimeErr != nil {
		return nil, runtimeErr
	}
	snapshot.DecisionRuntimeHash = runtimeHash
	snapshot.DecisionPrimitiveHash = c.decisionPrimitives.Hash()
	snapshot.ControlDecisionHash = c.controlDecisions.Hash()
	snapshot.SemanticRetrievalHash = activeSemanticRetrievalHash(c.semanticSettings)
	snapshot.Belief = executionPolicyBelief(c.session)
	snapshot.DiagnosticLoop = executionPolicyDiagnostic(c.session)
	if err := populateRunContractPolicySnapshot(snapshot, c.session); err != nil {
		return nil, err
	}
	var collectionErr error
	snapshot.ResultCollection, collectionErr = executionPolicyResultCollection(c.session, version)
	if collectionErr != nil {
		return nil, collectionErr
	}
	if version >= executionPolicyPreviousSnapshotVersion {
		snapshot.ResultContracts = executionPolicyResultContracts(c.session)
		snapshot.ExecutionRoutes = executionPolicyExecutionRoutes(c.session)
		if c.session.ActionCatalog != nil {
			snapshot.ActionCatalogHash = c.session.ActionCatalog.Hash
		}
		snapshot.MCPActionProviders = executionPolicyMCPActionProviders(c.session)
		snapshot.MCPWorkerPolicies = executionPolicyMCPWorkerPolicies(c.session)
		snapshot.ContextArtifacts = executionPolicyContextArtifacts(c.session)
	}
	snapshot.ContextQuery = contextQueryPolicyForMode(c.session.Config.ContextRouting.QueryMode)
	state := &executionPolicyState{
		snapshot:             snapshot,
		backendByName:        make(map[string]ExecutionBackendPolicySnapshot),
		modelRouteByModel:    make(map[string]ExecutionModelRouteSnapshot),
		environmentByBackend: make(map[string][]string),
		codexWorldByBackend:  make(map[string]executionPolicyCodexWorldState),
	}
	relevantCostTargets := make(map[string]struct{})

	if err := freezeProviderBackendPolicies(c, state, version); err != nil {
		return nil, err
	}

	for backend, cfg := range configuredCodexProviderConfigs(c) {
		backend = execution.CanonicalTargetBackendName(backend)
		environment, variables := captureExecutionPolicyEnvironment(cfg.InheritEnv)
		agentNetworkPolicies, networkDisabledByAgent, err := c.executionPolicyCodexAgentNetworkPolicies(backend)
		if err != nil {
			return nil, err
		}
		state.environmentByBackend[backend] = environment
		state.codexWorldByBackend[backend] = executionPolicyCodexWorldState{
			projectRoot:                c.projectDir,
			coordinatorNetworkDisabled: c.noNet,
			networkDisabledByAgent:     networkDisabledByAgent,
		}
		state.backendByName[backend] = ExecutionBackendPolicySnapshot{
			Backend: backend, Kind: string(execution.BackendKindAgent), MaxConcurrent: cfg.MaxConcurrent, IdentityHash: executionPolicyCodexIdentityHash(backend, cfg),
		}
		snapshot.ExecutionWorlds = append(snapshot.ExecutionWorlds, ExecutionWorldPolicySnapshot{
			Backend:                    backend,
			ExecutionWorld:             cfg.ExecutionWorld,
			ProjectRootHash:            ExecutionPolicyProjectRootHash(c.projectDir),
			CoordinatorNetworkDisabled: c.noNet,
			AgentNetworkPolicies:       agentNetworkPolicies,
			InheritEnv:                 variables,
		})
	}

	for _, input := range c.executionPolicyModelInputs() {
		if _, err := c.freezeExecutionModelRoute(state, input, version, relevantCostTargets); err != nil {
			return nil, err
		}
	}
	if err := c.freezeInputModelRoutes(state, version, relevantCostTargets); err != nil {
		return nil, err
	}
	if version >= executionPolicySnapshotVersion {
		prices := make([]cost.PriceSnapshot, 0, len(relevantCostTargets))
		for _, target := range slices.Sorted(maps.Keys(relevantCostTargets)) {
			if price, ok := c.session.CostCatalog.Resolve(target); ok {
				prices = append(prices, price)
			}
		}
		var err error
		snapshot.Cost, err = cost.NewPolicySnapshot(c.session.Config.CostPolicy, prices)
		if err != nil {
			return nil, fmt.Errorf("freeze execution cost policy: %w", err)
		}
	}

	for _, backend := range state.backendByName {
		snapshot.Backends = append(snapshot.Backends, backend)
	}
	sort.Slice(snapshot.Backends, func(i, j int) bool { return snapshot.Backends[i].Backend < snapshot.Backends[j].Backend })
	if version == executionPolicyLegacySnapshotVersion {
		sort.Slice(snapshot.ModelRoutes, func(i, j int) bool {
			if snapshot.ModelRoutes[i].Model != snapshot.ModelRoutes[j].Model {
				return snapshot.ModelRoutes[i].Model < snapshot.ModelRoutes[j].Model
			}
			return snapshot.ModelRoutes[i].LegacyProvider < snapshot.ModelRoutes[j].LegacyProvider
		})
	} else {
		sort.Slice(snapshot.ModelRoutes, func(i, j int) bool {
			if snapshot.ModelRoutes[i].Model != snapshot.ModelRoutes[j].Model {
				return snapshot.ModelRoutes[i].Model < snapshot.ModelRoutes[j].Model
			}
			if snapshot.ModelRoutes[i].Backend != snapshot.ModelRoutes[j].Backend {
				return snapshot.ModelRoutes[i].Backend < snapshot.ModelRoutes[j].Backend
			}
			return snapshot.ModelRoutes[i].ProviderKey < snapshot.ModelRoutes[j].ProviderKey
		})
		snapshot.ModelRoutes = slices.CompactFunc(snapshot.ModelRoutes, func(left, right ExecutionModelRouteSnapshot) bool {
			return left.Model == right.Model && left.Backend == right.Backend && left.ProviderKey == right.ProviderKey
		})
	}
	sort.Slice(snapshot.ExecutionWorlds, func(i, j int) bool { return snapshot.ExecutionWorlds[i].Backend < snapshot.ExecutionWorlds[j].Backend })
	for i := range snapshot.ExecutionWorlds {
		sort.Slice(snapshot.ExecutionWorlds[i].AgentNetworkPolicies, func(j, k int) bool {
			return snapshot.ExecutionWorlds[i].AgentNetworkPolicies[j].Agent < snapshot.ExecutionWorlds[i].AgentNetworkPolicies[k].Agent
		})
		sort.Slice(snapshot.ExecutionWorlds[i].InheritEnv, func(j, k int) bool {
			return snapshot.ExecutionWorlds[i].InheritEnv[j].Name < snapshot.ExecutionWorlds[i].InheritEnv[k].Name
		})
	}
	if model := snapshot.ResultRepairFallbackModel; model != "" {
		if _, err := admittedResultRepairTarget(snapshot, snapshot, model); err != nil {
			return nil, fmt.Errorf("result-repair-fallback-model: %w", err)
		}
	}
	configurationHash, err := c.mediaExecutionPolicyConfigurationHash(snapshot)
	if err != nil {
		return nil, err
	}
	snapshot.ConfigurationHash = configurationHash
	return state, nil
}

// freezeExecutionModelRoute resolves one model through the execution registry
// and, for a direct language model, its provider and API protocol. It records
// the route in state and returns the resolved backend kind.
func (c *Coordinator) freezeExecutionModelRoute(state *executionPolicyState, input executionPolicyModelInput, version int, relevantCostTargets map[string]struct{}) (execution.BackendKind, error) {
	target, err := c.resolveCanonicalTaskTarget(input.model, input.backendHint)
	if err != nil {
		return "", fmt.Errorf("resolve execution policy model route for %q: %w", input.model, err)
	}
	backend, err := c.ExecutionRegistry().ResolveBackend(target.Backend)
	if err != nil {
		return "", fmt.Errorf("resolve execution policy backend for %q: %w", input.model, err)
	}
	relevantCostTargets[target.String()] = struct{}{}
	route := ExecutionModelRouteSnapshot{
		Model:   input.model,
		Backend: execution.CanonicalTargetBackendName(target.Backend),
	}
	if version == executionPolicyLegacySnapshotVersion {
		route.LegacyProvider = execution.CanonicalTargetBackendName(input.backendHint)
	}
	if backend.Kind() == execution.BackendKindLLM {
		providerModel := target.Backend + "/" + target.Model
		policy, resolveErr := c.providerManager.ResolveProviderExecutionPolicy(providerModel)
		if resolveErr != nil {
			return "", fmt.Errorf("resolve execution policy provider for %q: %w", input.model, resolveErr)
		}
		route.ProviderKey = policy.ProviderKey
		route.APIProtocol, resolveErr = frozenProviderProtocol(c, providerModel, version)
		if resolveErr != nil {
			return "", resolveErr
		}
	}
	if input.backendHint == "" {
		state.modelRouteByModel[input.model] = route
	}
	state.snapshot.ModelRoutes = append(state.snapshot.ModelRoutes, route)
	return backend.Kind(), nil
}

// executionPolicyCodexAgentNetworkPolicies resolves the task-network setting
// for every configured agent whose current model route uses backend. The
// result is keyed by the agent definition's stable name because that is the
// identity carried into AttemptRequest.
func (c *Coordinator) executionPolicyCodexAgentNetworkPolicies(backend string) ([]ExecutionAgentNetworkPolicySnapshot, map[string]bool, error) {
	if c == nil || c.session == nil {
		return nil, nil, fmt.Errorf("execution policy Codex network policies require an initialized coordinator")
	}
	backend = execution.CanonicalTargetBackendName(backend)
	byAgent := make(map[string]bool)
	for configuredName, def := range c.session.Agents {
		if def == nil {
			continue
		}
		agentName := strings.TrimSpace(def.Name)
		if agentName == "" {
			agentName = configuredName
		}
		legacyProvider := strings.TrimSpace(def.SubagentProvider)
		if legacyProvider == "" {
			legacyProvider = c.session.Config.SubagentProviderDefault
		}
		models := make([]string, 0, 1+len(def.ExtraModels)+len(c.modelList))
		models = append(models, c.resolveAgentModel(def, ""))
		models = append(models, def.ExtraModels...)
		for _, model := range c.modelList {
			models = append(models, model.ID)
		}
		for _, model := range models {
			target, err := c.resolveCanonicalTaskTarget(model, legacyProvider)
			if err != nil {
				return nil, nil, fmt.Errorf("resolve Codex network policy for agent %q model %q: %w", configuredName, model, err)
			}
			if execution.CanonicalTargetBackendName(target.Backend) != backend {
				continue
			}
			networkDisabled := c.noNet || def.NoNet
			if prior, exists := byAgent[agentName]; exists && prior != networkDisabled {
				return nil, nil, fmt.Errorf("conflicting Codex network policy for agent %q", agentName)
			}
			byAgent[agentName] = networkDisabled
		}
	}
	policies := make([]ExecutionAgentNetworkPolicySnapshot, 0, len(byAgent))
	for agentName, networkDisabled := range byAgent {
		policies = append(policies, ExecutionAgentNetworkPolicySnapshot{Agent: agentName, NetworkDisabled: networkDisabled})
	}
	return policies, byAgent, nil
}

func executionPolicyCodexIdentityHash(backend string, cfg agent.SubagentProviderConfig) string {
	identity := struct {
		Backend            string   `json:"backend"`
		Type               string   `json:"type"`
		Command            []string `json:"command"`
		Protocol           string   `json:"protocol"`
		StartupTimeout     string   `json:"startup_timeout"`
		InterruptGrace     string   `json:"interrupt_grace"`
		ShutdownGrace      string   `json:"shutdown_grace"`
		MaxEventBytes      int64    `json:"max_event_bytes"`
		MaxTranscriptBytes int64    `json:"max_transcript_bytes"`
		ExecutionWorld     string   `json:"execution_world"`
		InheritEnv         []string `json:"inherit_env"`
		MaxConcurrent      int      `json:"max_concurrent"`
	}{
		Backend:            backend,
		Type:               cfg.Type,
		Command:            slices.Clone(cfg.Command),
		Protocol:           cfg.Protocol,
		StartupTimeout:     cfg.StartupTimeout,
		InterruptGrace:     cfg.InterruptGrace,
		ShutdownGrace:      cfg.ShutdownGrace,
		MaxEventBytes:      cfg.MaxEventBytes,
		MaxTranscriptBytes: cfg.MaxTranscriptBytes,
		ExecutionWorld:     cfg.ExecutionWorld,
		InheritEnv:         slices.Clone(cfg.InheritEnv),
		MaxConcurrent:      cfg.MaxConcurrent,
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		// The identity contains only scalar values and string slices, so this is
		// unreachable. Keep the fallback deterministic if that ever changes.
		encoded = []byte(backend)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func captureExecutionPolicyEnvironment(allowlist []string) ([]string, []ExecutionEnvironmentVariableSnapshot) {
	seen := make(map[string]struct{}, len(allowlist))
	environment := make([]string, 0, len(allowlist))
	variables := make([]ExecutionEnvironmentVariableSnapshot, 0, len(allowlist))
	for _, rawName := range allowlist {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		value, present := os.LookupEnv(name)
		variable := ExecutionEnvironmentVariableSnapshot{Name: name, Present: present}
		if present {
			variable.ValueHash = executionPolicyValueHash(name, value)
			environment = append(environment, name+"="+value)
		}
		variables = append(variables, variable)
	}
	return environment, variables
}

func executionPolicyValueHash(name, value string) string {
	sum := sha256.Sum256([]byte(name + "\x00" + value))
	return hex.EncodeToString(sum[:])
}

// ExecutionPolicyProjectRootHash identifies an execution-world project root
// using the versioned policy's existing hash domain. Consumers that compare
// explicitly owned roots must use this encoding rather than guessing hashes.
func ExecutionPolicyProjectRootHash(root string) string {
	return executionPolicyValueHash("codex_project_root", root)
}

func executionPolicyConfigurationHash(snapshot *ExecutionPolicySnapshot) (string, error) {
	if snapshot == nil {
		return "", fmt.Errorf("execution policy snapshot is nil")
	}
	copySnapshot := cloneExecutionPolicySnapshot(snapshot)
	copySnapshot.ConfigurationHash = ""
	encoded, err := json.Marshal(copySnapshot)
	if err != nil {
		return "", fmt.Errorf("marshal execution policy snapshot: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func cloneExecutionPolicySnapshot(snapshot *ExecutionPolicySnapshot) *ExecutionPolicySnapshot {
	if snapshot == nil {
		return nil
	}
	clone := *snapshot
	clone.Launch = cloneLaunchSettings(snapshot.Launch)
	clone.Media = snapshot.Media.clone()
	clone.Backends = slices.Clone(snapshot.Backends)
	clone.ModelRoutes = slices.Clone(snapshot.ModelRoutes)
	clone.InputModelRoutes = cloneExecutionInputModelRoutes(snapshot.InputModelRoutes)
	clone.ResultContracts = slices.Clone(snapshot.ResultContracts)
	clone.ResultCollection = cloneExecutionResultCollectionPolicy(snapshot.ResultCollection)
	clone.ExecutionRoutes = slices.Clone(snapshot.ExecutionRoutes)
	clone.MCPActionProviders = slices.Clone(snapshot.MCPActionProviders)
	clone.MCPWorkerPolicies = slices.Clone(snapshot.MCPWorkerPolicies)
	clone.ContextArtifacts = cloneExecutionContextArtifactPolicy(snapshot.ContextArtifacts)
	if snapshot.Belief != nil {
		clone.Belief = new(*snapshot.Belief)
	}
	if snapshot.DiagnosticLoop != nil {
		clone.DiagnosticLoop = new(*snapshot.DiagnosticLoop)
	}
	if snapshot.ContextQuery != nil {
		clone.ContextQuery = new(*snapshot.ContextQuery)
	}
	clone.Cost = cost.ClonePolicySnapshot(snapshot.Cost)
	clone.ExecutionWorlds = make([]ExecutionWorldPolicySnapshot, len(snapshot.ExecutionWorlds))
	for i := range snapshot.ExecutionWorlds {
		clone.ExecutionWorlds[i] = snapshot.ExecutionWorlds[i]
		clone.ExecutionWorlds[i].AgentNetworkPolicies = slices.Clone(snapshot.ExecutionWorlds[i].AgentNetworkPolicies)
		clone.ExecutionWorlds[i].InheritEnv = slices.Clone(snapshot.ExecutionWorlds[i].InheritEnv)
	}
	return &clone
}

// ValidateExecutionPolicySnapshot verifies the durable structure and its
// original configuration hash without changing policy or initializing runtime.
func ValidateExecutionPolicySnapshot(snapshot *ExecutionPolicySnapshot) error {
	return validateExecutionPolicySnapshot(snapshot)
}

func validateExecutionPolicySnapshot(snapshot *ExecutionPolicySnapshot) error {
	if snapshot == nil {
		return fmt.Errorf("execution policy snapshot is missing")
	}
	if !supportedExecutionPolicySnapshotVersion(snapshot.Version) {
		return fmt.Errorf("execution policy snapshot version %d is unsupported", snapshot.Version)
	}
	if isSelectedDependencyPolicyVersion(snapshot.Version) {
		if !validFullContentHash(snapshot.DependencyResultViewsHash) {
			return fmt.Errorf("selected dependency policy hash is missing or invalid")
		}
	} else if snapshot.DependencyResultViewsHash != "" {
		return fmt.Errorf("historical execution policy cannot contain selected dependency views")
	}
	if snapshot.ResultCollection != nil && snapshot.Version < executionPolicySnapshotVersion {
		return fmt.Errorf("legacy execution policy cannot contain result collection")
	}
	if err := validateExecutionResultCollectionPolicy(snapshot.ResultCollection); err != nil {
		return err
	}
	if err := validateExecutionBeliefSnapshot(snapshot.Belief); err != nil {
		return err
	}
	if err := validateExecutionDiagnosticSnapshot(snapshot.DiagnosticLoop); err != nil {
		return err
	}
	if err := validateOptionalPolicyFields(snapshot); err != nil {
		return err
	}
	if len(snapshot.Backends) == 0 {
		return fmt.Errorf("execution policy snapshot has no backends")
	}
	for _, backend := range snapshot.Backends {
		if strings.TrimSpace(backend.Backend) == "" || strings.TrimSpace(backend.IdentityHash) == "" {
			return fmt.Errorf("execution policy snapshot backend identity is incomplete")
		}
	}
	if err := validateExecutionProtocolPolicy(snapshot); err != nil {
		return err
	}
	if snapshot.Version >= executionPolicyPreviousSnapshotVersion {
		for _, route := range snapshot.ModelRoutes {
			if strings.TrimSpace(route.LegacyProvider) != "" {
				return fmt.Errorf("execution policy snapshot v%d writes legacy_provider", snapshot.Version)
			}
		}
	}
	if err := validateExecutionMCPWorkerPolicies(snapshot.MCPWorkerPolicies); err != nil {
		return err
	}
	if model := snapshot.ResultRepairFallbackModel; model != "" {
		if _, err := admittedResultRepairTarget(snapshot, snapshot, model); err != nil {
			return err
		}
	}
	if err := validateExecutionInputModelRoutes(snapshot); err != nil {
		return err
	}
	if snapshot.Version < executionPolicyPreviousSnapshotVersion && len(snapshot.MCPWorkerPolicies) > 0 {
		return fmt.Errorf("legacy snapshot cannot pin MCP worker policies")
	}
	if err := validateExecutionPolicyMCPActionProviders(snapshot.Version, snapshot.MCPActionProviders); err != nil {
		return err
	}
	if err := validateExecutionContextArtifactPolicy(snapshot.Version, snapshot.ContextArtifacts); err != nil {
		return err
	}
	if err := validateContextQueryPolicy(snapshot.ContextQuery); err != nil {
		return err
	}
	if snapshot.Version < executionPolicySnapshotVersion && snapshot.ContextQuery != nil {
		return fmt.Errorf("historical execution policy snapshot cannot pin active context queries")
	}
	if snapshot.Version < executionPolicySnapshotVersion && snapshot.Cost != nil {
		return fmt.Errorf("execution policy snapshot v%d cannot pin cost policy", snapshot.Version)
	}
	if err := cost.ValidatePolicySnapshot(snapshot.Cost); err != nil {
		return fmt.Errorf("execution policy snapshot cost: %w", err)
	}
	if err := validateExecutionPolicyWorlds(snapshot.ExecutionWorlds); err != nil {
		return err
	}
	if err := validateMediaPolicySnapshot(snapshot.Media, snapshot); err != nil {
		return err
	}
	if strings.TrimSpace(snapshot.ConfigurationHash) == "" {
		return fmt.Errorf("execution policy snapshot configuration hash is missing")
	}
	hash, err := executionPolicyConfigurationHash(snapshot)
	if err != nil {
		return err
	}
	if hash != snapshot.ConfigurationHash {
		return fmt.Errorf("execution policy snapshot configuration hash does not match its contents")
	}
	return nil
}

func validateExecutionPolicyWorlds(worlds []ExecutionWorldPolicySnapshot) error {
	for _, world := range worlds {
		if strings.TrimSpace(world.Backend) == "" || strings.TrimSpace(world.ProjectRootHash) == "" {
			return fmt.Errorf("execution policy snapshot execution world is incomplete")
		}
		seenAgents := make(map[string]struct{}, len(world.AgentNetworkPolicies))
		for _, policy := range world.AgentNetworkPolicies {
			if strings.TrimSpace(policy.Agent) == "" {
				return fmt.Errorf("execution policy snapshot agent network policy is incomplete")
			}
			if _, duplicate := seenAgents[policy.Agent]; duplicate {
				return fmt.Errorf("execution policy snapshot repeats network policy for agent %q", policy.Agent)
			}
			seenAgents[policy.Agent] = struct{}{}
		}
	}
	return nil
}

func supportedExecutionPolicySnapshotVersion(version int) bool {
	return version == executionPolicyLegacySnapshotVersion || version == executionPolicyPreviousSnapshotVersion || version == executionPolicySnapshotVersion || version == selectedDependencyPolicyVersion || version == explicitProtocolFullPolicyVersion || version == explicitProtocolSelectedPolicyVersion
}

func (s *executionPolicyState) teamMaxConcurrent() int {
	if s == nil || s.snapshot == nil {
		return 0
	}
	return s.snapshot.TeamMaxConcurrent
}

func (c *Coordinator) teamConcurrencyLimit() int {
	if c != nil && c.executionPolicy != nil {
		return c.executionPolicy.teamMaxConcurrent()
	}
	if c == nil {
		return 0
	}
	// Compatibility for minimal unit-test coordinators that deliberately do not
	// construct a production execution boundary.
	return c.maxConcurrent
}

// executionPolicyDefaultLLMBackend is the sole default-routing source once a
// production coordinator has constructed its policy state. It prevents a
// later mutation of TeamConfig from silently sending a bare model selector to
// a different backend mid-run.
func (c *Coordinator) executionPolicyDefaultLLMBackend() string {
	if c != nil && c.executionPolicy != nil && c.executionPolicy.snapshot != nil && c.executionPolicy.snapshot.DefaultLLMBackend != "" {
		return c.executionPolicy.snapshot.DefaultLLMBackend
	}
	if c != nil && c.session != nil {
		if backend := execution.CanonicalTargetBackendName(c.session.Config.DefaultLLMBackend); backend != "" {
			return backend
		}
	}
	return execution.OllamaBackendName
}

func (s *executionPolicyState) providerPolicyForModel(model string) (ExecutionBackendPolicySnapshot, bool) {
	if s == nil || s.snapshot == nil {
		return ExecutionBackendPolicySnapshot{}, false
	}
	if route, ok := s.modelRouteByModel[model]; ok {
		policy, ok := s.backendByName[route.Backend]
		return policy, ok && policy.Kind == string(execution.BackendKindLLM)
	}
	selector, err := execution.ParseExecutionSelector(model)
	if err != nil {
		return ExecutionBackendPolicySnapshot{}, false
	}
	backend := execution.CanonicalTargetBackendName(selector.Backend)
	if backend == "" {
		backend = s.snapshot.DefaultLLMBackend
	}
	policy, ok := s.backendByName[backend]
	if !ok || policy.Kind != string(execution.BackendKindLLM) {
		// ProviderManager's compatibility behavior routes an unknown prefix to
		// the local provider. Preserve that routing without consulting live
		// ProviderManager state after the snapshot is frozen.
		policy, ok = s.backendByName[execution.OllamaBackendName]
	}
	return policy, ok && policy.Kind == string(execution.BackendKindLLM)
}

func (s *executionPolicyState) backendPolicy(target execution.ExecutionTarget) (ExecutionBackendPolicySnapshot, bool) {
	if s == nil {
		return ExecutionBackendPolicySnapshot{}, false
	}
	policy, ok := s.backendByName[execution.CanonicalTargetBackendName(target.Backend)]
	if policy.Kind == string(execution.BackendKindAgent) && !policySnapshotUsesBackend(s.snapshot, policy.Backend) {
		return ExecutionBackendPolicySnapshot{}, false
	}
	return policy, ok
}

func (s *executionPolicyState) environmentForBackend(backend string) []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s.environmentByBackend[execution.CanonicalTargetBackendName(backend)])
}

func (s *executionPolicyState) codexExecutionWorld(backend string, agentDef *agent.AgentDef) (string, bool, error) {
	if s == nil {
		return "", false, fmt.Errorf("execution policy snapshot is unavailable")
	}
	if !policySnapshotUsesBackend(s.snapshot, execution.CanonicalTargetBackendName(backend)) {
		return "", false, fmt.Errorf("agent backend %q has no frozen model route", backend)
	}
	world, ok := s.codexWorldByBackend[execution.CanonicalTargetBackendName(backend)]
	if !ok || strings.TrimSpace(world.projectRoot) == "" {
		return "", false, fmt.Errorf("execution policy snapshot has no Codex execution world for backend %q", backend)
	}
	if agentDef == nil {
		return world.projectRoot, world.coordinatorNetworkDisabled, nil
	}
	agentName := strings.TrimSpace(agentDef.Name)
	if agentName == "" {
		return "", false, fmt.Errorf("execution policy snapshot cannot resolve an unnamed Codex agent")
	}
	networkDisabled, ok := world.networkDisabledByAgent[agentName]
	if !ok {
		return "", false, fmt.Errorf("execution policy snapshot has no network policy for Codex agent %q on backend %q", agentName, backend)
	}
	return world.projectRoot, networkDisabled, nil
}

// ExecutionPolicySnapshot returns a defensive copy of the immutable policy
// admitted for this coordinator. It deliberately excludes raw child
// environment values.
func (c *Coordinator) ExecutionPolicySnapshot() *ExecutionPolicySnapshot {
	if c == nil || c.executionPolicy == nil {
		return nil
	}
	return cloneExecutionPolicySnapshot(c.executionPolicy.snapshot)
}

func (c *Coordinator) executionEnvironmentForBackend(backend string, fallbackAllowlist []string) []string {
	if c != nil && c.executionPolicy != nil {
		return c.executionPolicy.environmentForBackend(backend)
	}
	// Compatibility for deliberately minimal unit-test coordinators. Production
	// coordinators always have executionPolicy before a provider can start.
	return buildAllowlistedEnvironment(fallbackAllowlist)
}

// codexExecutionWorld returns only values frozen in executionPolicy for a
// production coordinator. It intentionally fails closed when a task presents
// an agent that was not part of the admitted Codex route. The live fallback is
// retained solely for minimal, hand-built unit-test coordinators that have no
// execution policy state.
func (c *Coordinator) codexExecutionWorld(backend string, agentDef *agent.AgentDef) (string, bool, error) {
	if c == nil {
		return "", false, fmt.Errorf("codex execution world requires a coordinator")
	}
	if c.executionPolicy != nil {
		return c.executionPolicy.codexExecutionWorld(backend, agentDef)
	}
	networkDisabled := c.noNet
	if agentDef != nil && agentDef.NoNet {
		networkDisabled = true
	}
	return c.projectDir, networkDisabled, nil
}

func (c *Coordinator) ensureExecutionPolicySnapshot() error {
	if c == nil || c.executionPolicy == nil {
		return nil
	}
	current, err := newExecutionPolicyState(c)
	if err != nil {
		return fmt.Errorf("resolve execution policy snapshot: %w", err)
	}
	if current.snapshot.ConfigurationHash != c.executionPolicy.snapshot.ConfigurationHash {
		return fmt.Errorf("execution policy changed after coordinator startup\n%s", executionPolicyDifferences(c.executionPolicy.snapshot, current.snapshot))
	}

	var persisted *ExecutionPolicySnapshot
	c.viewSessionData(func(sd *SessionData) {
		persisted = cloneExecutionPolicySnapshot(sd.ExecutionPolicySnapshot)
	})
	journalSnapshot, err := c.canonicalExecutionPolicySnapshot()
	if err != nil {
		return err
	}
	if journalSnapshot != nil {
		if err := c.adoptFrozenInputModelRoutes(journalSnapshot); err != nil {
			return err
		}
		if persisted == nil || persisted.ConfigurationHash != journalSnapshot.ConfigurationHash {
			if err := c.mutateSessionData(func(sd *SessionData) error {
				sd.ExecutionPolicySnapshot = cloneExecutionPolicySnapshot(journalSnapshot)
				return nil
			}); err != nil {
				return fmt.Errorf("repair execution policy snapshot projection: %w", err)
			}
			if err := c.persistSession("persist event-authoritative execution policy snapshot"); err != nil {
				return err
			}
		}
		matchesCurrent, matchErr := c.executionPolicySnapshotMatchesCurrent(journalSnapshot)
		if matchErr != nil {
			return matchErr
		}
		if !matchesCurrent {
			return c.executionPolicySnapshotDriftError(journalSnapshot)
		}
		return nil
	}
	if persisted != nil {
		if err := validateExecutionPolicySnapshot(persisted); err != nil {
			return err
		}
		return fmt.Errorf("execution policy snapshot is missing from the event journal")
	}

	if len(c.getInterruptedTasks()) > 0 {
		return fmt.Errorf("legacy session has interrupted tasks but no execution policy snapshot; start a new session before resuming")
	}
	if c.eventStore == nil {
		return fmt.Errorf("execution policy snapshot requires an available event journal")
	}
	payload, err := json.Marshal(c.executionPolicy.snapshot)
	if err != nil {
		return fmt.Errorf("marshal execution policy snapshot: %w", err)
	}
	key := "execution-policy-snapshot:" + c.executionPolicy.snapshot.ConfigurationHash
	if _, err := c.EventJournal().Append(context.Background(), RunEvent{
		Type: string(EventExecutionPolicySnapshot), Actor: "coordinator", IdempotencyKey: key, Payload: payload,
	}); err != nil {
		return fmt.Errorf("append execution policy snapshot: %w", err)
	}
	journalSnapshot, err = c.canonicalExecutionPolicySnapshot()
	if err != nil {
		return fmt.Errorf("verify appended execution policy snapshot: %w", err)
	}
	if journalSnapshot == nil {
		return fmt.Errorf("appended execution policy snapshot is not visible in the active event journal lineage")
	}
	if journalSnapshot.ConfigurationHash != c.executionPolicy.snapshot.ConfigurationHash {
		return fmt.Errorf("appended execution policy snapshot does not match the active policy (event_store=%s current=%s)", journalSnapshot.ConfigurationHash, c.executionPolicy.snapshot.ConfigurationHash)
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		sd.ExecutionPolicySnapshot = cloneExecutionPolicySnapshot(c.executionPolicy.snapshot)
		return nil
	}); err != nil {
		return fmt.Errorf("update execution policy snapshot projection: %w", err)
	}
	if err := c.persistSession("persist execution policy snapshot"); err != nil {
		return err
	}
	return nil
}

// executionPolicySnapshotMatchesCurrent verifies that the live admission
// inputs still match a durable snapshot without treating current config as
// migration evidence. It is a normal admission-drift guard: v3 is rebuilt
// with its historical hash shape only so an unchanged pre-v4 workspace can
// remain readable until the materializer writes an explicit v4 migration.
func (c *Coordinator) executionPolicySnapshotMatchesCurrent(snapshot *ExecutionPolicySnapshot) (bool, error) {
	if err := validateExecutionPolicySnapshot(snapshot); err != nil {
		return false, err
	}
	if snapshot != nil && snapshot.Version == executionPolicyLegacySnapshotVersion && len(executionPolicyMCPWorkerPolicies(c.session)) > 0 {
		return false, fmt.Errorf("legacy execution policy cannot pin MCP worker policies; start a new session with --new")
	}
	if err := c.checkLegacySnapshotMCPActionProviders(snapshot); err != nil {
		return false, err
	}
	current, err := c.executionPolicySnapshotForComparison(snapshot)
	if err != nil {
		return false, err
	}
	if current.ConfigurationHash == snapshot.ConfigurationHash {
		return true, nil
	}
	return compatibleUnusedExecutionEnvironment(snapshot, current)
}

func (c *Coordinator) executionPolicySnapshotForComparison(snapshot *ExecutionPolicySnapshot) (*ExecutionPolicySnapshot, error) {
	current, err := newExecutionPolicyStateForVersion(c, snapshot.Version)
	if err != nil {
		return nil, fmt.Errorf("resolve execution policy snapshot compatibility: %w", err)
	}
	if snapshot.Launch == nil {
		current.snapshot.Launch = nil
		current.snapshot.ConfigurationHash, err = executionPolicyConfigurationHash(current.snapshot)
		if err != nil {
			return nil, err
		}
	}
	// The absence of this field is itself historical tool policy. Compare
	// the original serialization shape only when no authored transport change
	// exists; the current new-session default cannot migrate a live session.
	if snapshot.ResultCollection == nil && !hasExplicitResultTransportSettings(c.session) {
		current.snapshot.ResultCollection = nil
		current.snapshot.ConfigurationHash, err = executionPolicyConfigurationHash(current.snapshot)
		if err != nil {
			return nil, err
		}
	}
	return current.snapshot, nil
}

// canonicalExecutionPolicySnapshot reads the active branch's event-first
// policy record. The session checkpoint is a projection only and must never supply an
// execution policy that the event journal cannot corroborate.
func (c *Coordinator) canonicalExecutionPolicySnapshot() (*ExecutionPolicySnapshot, error) {
	if c == nil || c.eventStore == nil {
		return nil, nil
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		return nil, fmt.Errorf("read execution policy event journal: %w", err)
	}
	var tree *SessionTree
	if c.session != nil {
		tree, err = LoadSessionTree(c.canonicalJournalOwner().session.Workspace)
		if err != nil {
			return nil, fmt.Errorf("load execution policy session tree: %w", err)
		}
	}
	branch := c.activeBranchID()
	return c.cachedExecutionPolicyProjection(context.Background(), FilterEventsForBranch(events, tree, branch))
}

// activeSemanticRetrievalHash pins semantic settings only in active and auto
// mode; off and shadow never change selection, so they never affect resume.
func activeSemanticRetrievalHash(settings semantic.Settings) string {
	if !settings.ChangesSelection() {
		return ""
	}
	return settings.Hash()
}

func validateOptionalPolicyFields(snapshot *ExecutionPolicySnapshot) error {
	mode, err := normalizeOperationMode(snapshot.OperationPolicy)
	if err != nil || mode != snapshot.OperationPolicy || (mode == "" && snapshot.OperationPolicyHash != "") || (mode != "" && !validFullContentHash(snapshot.OperationPolicyHash)) {
		return fmt.Errorf("invalid operation policy snapshot")
	}
	if snapshot.DecisionRuntimeHash != "" && !decisionDigestPattern.MatchString(snapshot.DecisionRuntimeHash) {
		return fmt.Errorf("invalid decision runtime hash")
	}
	if snapshot.DecisionPrimitiveHash != "" && !decisionDigestPattern.MatchString(snapshot.DecisionPrimitiveHash) {
		return fmt.Errorf("invalid decision primitive policy hash")
	}
	if snapshot.PlanDispatchHash != "" && !decisionDigestPattern.MatchString(snapshot.PlanDispatchHash) {
		return fmt.Errorf("invalid plan dispatch policy hash")
	}
	if snapshot.StaticWorkflowHash != "" && !decisionDigestPattern.MatchString(snapshot.StaticWorkflowHash) {
		return fmt.Errorf("invalid static workflow policy hash")
	}
	if snapshot.ControlDecisionHash != "" && !decisionDigestPattern.MatchString(snapshot.ControlDecisionHash) {
		return fmt.Errorf("invalid control decision policy hash")
	}
	if snapshot.SemanticRetrievalHash != "" && !decisionDigestPattern.MatchString(snapshot.SemanticRetrievalHash) {
		return fmt.Errorf("invalid semantic retrieval policy hash")
	}
	if snapshot.Launch != nil {
		if snapshot.Version < executionPolicySnapshotVersion {
			return fmt.Errorf("historical execution policy cannot contain launch settings")
		}
		return snapshot.Launch.validate()
	}
	return nil
}
