package team

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/decisionrt/catalog"
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
	hulog "github.com/kjelly/hufu/internal/log"
	"github.com/kjelly/hufu/internal/mcp"
	"github.com/kjelly/hufu/internal/media"
	"github.com/kjelly/hufu/internal/semantic"
	"github.com/kjelly/hufu/internal/skill"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/team/preset"
	"github.com/kjelly/hufu/internal/yamlutil"
)

type TeamSession struct {
	// MediaPolicy is the trusted host policy; the team can only restrict it.
	MediaPolicy                     *media.Policy
	requestAcceptanceInputInstalled bool
	compositionSources              map[string]compositionAgentSource // Process-local, never part of runtime policy.
	// LaunchOptions opts command-created coordinators into restorable startup
	// settings. Credentials and arbitrary command/environment text are excluded.
	LaunchOptions *LaunchOptions
	// RestoredLaunchSettings distinguishes saved empty selectors from a
	// request to inherit today's host defaults.
	RestoredLaunchSettings bool

	Config            agent.TeamConfig
	DecisionAuthoring DecisionAuthoringMetadata
	Dir               string
	Workspace         string
	Scope             WorkspaceScope
	// WorkspaceLease holds the managed runtime lock for the lifetime of the
	// coordinator. It is process-local and is never serialized.
	WorkspaceLease io.Closer
	// WorkspaceVersion is the process-local workspace versioning binding
	// (mode, identities, and whether the project lock is held). It is set by
	// the command layer and is never serialized.
	WorkspaceVersion WorkspaceVersionContext
	Agents           map[string]*agent.AgentDef
	MCPServers       map[string]mcp.MCPServerConfig
	Skills           []*skill.SkillDef
	ContractTasks    []TaskDef // Optional static task contracts used by preflight tooling and policy binding.
	// ResultContracts holds the compiled result contract schemas, keyed by
	// contract ID, and AgentResultContracts binds each worker (by lower-case
	// agent name) to its default contract. Neither is persisted; admitted
	// occurrences carry only a ResultContractRef.
	ResultContracts      map[string]*CompiledResultContract
	AgentResultContracts map[string]ResultContractRef
	// Belief is compiled from the owning team's immutable model input.
	Belief *CompiledBelief
	// DiagnosticLoop contains prepared contracts only, with no execution path.
	DiagnosticLoop *CompiledDiagnosticLoop
	// ExecutionRouteConfigs are hufu.yaml's execution routes, supplied by the
	// host before the coordinator is built. ExecutionRoutes holds the
	// compiled routes the team binds, by name, and AgentExecutionRoutes binds
	// each worker (by lower-case agent name) to one. None is persisted;
	// admitted occurrences carry an ExecutionRouteBinding.
	ExecutionRouteConfigs map[string]config.ExecutionRouteConfig
	// GlobalControlDecisions is hufu.yaml's control-decisions block, supplied
	// by the host before the coordinator is built. The team's own block
	// (Config.ControlDecisions) overrides it field by field.
	GlobalDecisionRuntime  settings.Config
	GlobalControlDecisions control.Config
	// GlobalSemanticRetrieval is hufu.yaml's semantic-retrieval block; the
	// team's own block (Config.SemanticRetrieval) overrides it field by field.
	GlobalSemanticRetrieval semantic.Config
	// CostCatalog is the host's validated global/project price catalog. It is
	// immutable after setup and contains no provider credentials or endpoints.
	CostCatalog          cost.Catalog
	ExecutionRoutes      map[string]*ExecutionRouteDefinition
	AgentExecutionRoutes map[string]string
	// RunInputDefinitions is the normalized, immutable typed invocation-input
	// contract declared by the team manifest.
	RunInputDefinitions []RunInputDefinition
	// InvariantCatalog is immutable repository-owned policy loaded from the
	// team's invariants.yaml. It is never populated from model output or memory.
	InvariantCatalog []InvariantDefinition
	// ProviderRegistry is injected by the host at load time. It stays outside
	// persistent session data so a resumed workflow rebinds only to providers
	// explicitly registered by the current host process.
	ProviderRegistry *ProviderRegistry
	// ActionCatalog is the action catalog frozen at load time; nil when the
	// team declares none. actionCatalogFindings holds its structural findings.
	ActionCatalog         *ActionCatalogSnapshot
	actionCatalogFindings []ContractFinding
}

type agentFrontmatter struct {
	Name                   string                            `yaml:"name"`
	Description            string                            `yaml:"description"`
	Role                   string                            `yaml:"role"`
	Preset                 string                            `yaml:"preset"`
	Tools                  any                               `yaml:"tools"`  // string, []string, or {allowed: [...], denied: [...]}
	Skills                 any                               `yaml:"skills"` // string or []string (YAML list)
	Guard                  []string                          `yaml:"guard"`
	Model                  string                            `yaml:"model"`
	ExtraModels            []string                          `yaml:"extra-models"`
	Temperature            string                            `yaml:"temperature"`
	MaxTokens              string                            `yaml:"max-tokens"`
	TopP                   string                            `yaml:"top-p"`
	TopK                   string                            `yaml:"top-k"`
	ReasoningEffort        string                            `yaml:"reasoning-effort"`
	ReasoningEffortByModel map[string]string                 `yaml:"reasoning-effort-by-model"`
	Timeout                int64                             `yaml:"timeout"`
	MaxRetries             any                               `yaml:"max-retries"` // int or string
	MaxSteps               int                               `yaml:"max-steps"`
	ProviderURL            string                            `yaml:"provider-url"`
	AllowedPaths           any                               `yaml:"allowed-paths"` // string or []string
	RestrictedPath         string                            `yaml:"restricted-path"`
	NoNet                  bool                              `yaml:"no-net"`
	ForceMCP               bool                              `yaml:"force-mcp"`
	RestrictedSSH          *sshpolicy.RolePolicy             `yaml:"restricted-ssh,omitempty"`
	Shell                  string                            `yaml:"shell"`
	MCPTools               map[string]agent.MCPToolConfig    `yaml:"mcp-tools"`
	Requirements           agent.ContractRequirements        `yaml:"requires"`
	SideEffect             string                            `yaml:"side_effect"`
	Recovery               string                            `yaml:"recovery"`
	SubagentProvider       string                            `yaml:"subagent-provider"`
	ReconcileTool          string                            `yaml:"reconcile-tool"`
	ToolRecovery           map[string]agent.ToolRecoveryDecl `yaml:"tool-recovery"`
	MemoryID               string                            `yaml:"memory-id"`
	Memory                 rawWorkerMemoryPolicy             `yaml:"memory"`
	ResultContract         *agent.ResultContractSpec         `yaml:"result-contract"`
	WorkerWorkspace        *agent.WorkerWorkspaceSpec        `yaml:"worker-workspace"`
	ExecutionRoute         string                            `yaml:"execution-route"`
	ResultTransport        agent.ResultTransport             `yaml:"result-transport"`
}

// teamConfigYAML is the legacy flat team.yaml/team.yml shape: every
// authoring field at the top level (teamManifestSpecFields, shared
// verbatim with the hufu.io/v1alpha1 `spec:` block — see
// team_manifest.go and docs/archive/implementation-plans/team-schema-versioning.md §7),
// plus the legacy-only `advanced:` alias namespace.
type teamConfigYAML struct {
	teamManifestSpecFields `yaml:",inline"`
	Advanced               rawAdvancedSection `yaml:"advanced"`
	requestSet             bool
	contractCollection     string // Authored path; process-local, never hashed or persisted.
}

// rawAdvancedSection is the authoring-time `advanced:` namespace (spec.md
// Specification 01 §9): a purely optional alternative spelling for these
// same fields at the top level. mergeAdvancedNamespace folds it back into
// the legacy top-level fields before other config mapping runs. Tasks is a
// read alias normalized separately by normalizeManifestContracts, which checks
// key presence before clearing alias fields. loadTeamContractTasks re-decodes
// through that same path as the source of session.ContractTasks.
type rawAdvancedSection struct {
	Workflow     agent.WorkflowConfig     `yaml:"workflow"`
	Tasks        []TaskDef                `yaml:"tasks"`
	Reliability  rawReliabilityConfig     `yaml:"reliability"`
	Verification agent.VerificationConfig `yaml:"verification"`
	Retry        agent.RetryConfig        `yaml:"retry"`
}

// mergeAdvancedNamespace normalizes yc.Advanced's fields into yc's
// legacy top-level fields. A field defined in both forms fails closed
// (Specification 01 §9 "Conflict Rule": "Hufu must not silently choose
// one") rather than picking a winner.
func mergeAdvancedNamespace(yc *teamConfigYAML) error {
	if len(yc.Advanced.Workflow.Phases) > 0 {
		if len(yc.Workflow.Phases) > 0 {
			return errors.New("\"workflow\" is defined both at the top level and under \"advanced\"; remove one")
		}
		yc.Workflow = yc.Advanced.Workflow
	}
	if !reflect.DeepEqual(yc.Advanced.Reliability, rawReliabilityConfig{}) {
		if !reflect.DeepEqual(yc.Reliability, rawReliabilityConfig{}) {
			return errors.New("\"reliability\" is defined both at the top level and under \"advanced\"; remove one")
		}
		yc.Reliability = yc.Advanced.Reliability
	}
	if !reflect.DeepEqual(yc.Advanced.Verification, agent.VerificationConfig{}) {
		if !reflect.DeepEqual(yc.Verification, agent.VerificationConfig{}) {
			return errors.New("\"verification\" is defined both at the top level and under \"advanced\"; remove one")
		}
		yc.Verification = yc.Advanced.Verification
	}
	if !reflect.DeepEqual(yc.Advanced.Retry, agent.RetryConfig{}) {
		if !reflect.DeepEqual(yc.Retry, agent.RetryConfig{}) {
			return errors.New("\"retry\" is defined both at the top level and under \"advanced\"; remove one")
		}
		yc.Retry = yc.Advanced.Retry
	}
	return nil
}

type rawCompactionPolicy struct {
	MaxHistoryMessages          *int `yaml:"max-history-messages"`
	RetainHistoryMessages       *int `yaml:"retain-history-messages"`
	VerifiedHistoryTargetTokens *int `yaml:"verified-history-target-tokens"`
	ToolOutputMaxBytes          *int `yaml:"tool-output-max-bytes"`
	ToolOutputMaxRunes          *int `yaml:"tool-output-max-runes"`
	ToolOutputMaxTokens         *int `yaml:"tool-output-max-tokens"`
	DiagnosticMaxLines          *int `yaml:"diagnostic-max-lines"`
	DiagnosticMaxTokens         *int `yaml:"diagnostic-max-tokens"`
}

func (r rawCompactionPolicy) apply(base agent.CompactionPolicy) (agent.CompactionPolicy, error) {
	p := base
	if r.MaxHistoryMessages != nil {
		p.MaxHistoryMessages = *r.MaxHistoryMessages
	}
	if r.RetainHistoryMessages != nil {
		p.RetainHistoryMessages = *r.RetainHistoryMessages
	}
	if r.VerifiedHistoryTargetTokens != nil {
		p.VerifiedHistoryTargetTokens = *r.VerifiedHistoryTargetTokens
	}
	if r.ToolOutputMaxBytes != nil {
		p.ToolOutputMaxBytes = *r.ToolOutputMaxBytes
	}
	if r.ToolOutputMaxRunes != nil {
		p.ToolOutputMaxRunes = *r.ToolOutputMaxRunes
	}
	if r.ToolOutputMaxTokens != nil {
		p.ToolOutputMaxTokens = *r.ToolOutputMaxTokens
	}
	if r.DiagnosticMaxLines != nil {
		p.DiagnosticMaxLines = *r.DiagnosticMaxLines
	}
	if r.DiagnosticMaxTokens != nil {
		p.DiagnosticMaxTokens = *r.DiagnosticMaxTokens
	}
	if err := p.Validate(); err != nil {
		return agent.CompactionPolicy{}, fmt.Errorf("invalid compaction config: %w", err)
	}
	return p, nil
}

type rawMemoryLearningPolicy struct {
	Mode                string   `yaml:"mode"`
	PolicyVersion       string   `yaml:"policy-version"`
	PriorAlpha          *float64 `yaml:"prior-alpha"`
	PriorBeta           *float64 `yaml:"prior-beta"`
	UtilityPercentile   *float64 `yaml:"utility-percentile"`
	MaxCreditPerSignal  *float64 `yaml:"max-credit-per-signal"`
	MinConfirmedSupport *int     `yaml:"min-confirmed-support"`
	MinIndependentTasks *int     `yaml:"min-independent-tasks"`
	MaxHarmRate         *float64 `yaml:"max-harm-rate"`
	StaleAfter          string   `yaml:"stale-after"`
}

type rawDelegationPolicy struct {
	PlanDispatch   *agent.PlanDispatchPolicy `yaml:"plan-dispatch"`
	AllowedWorkers []string                  `yaml:"allowed-workers"`
	InitialBatch   struct {
		Agents        []string `yaml:"agents"`
		Exact         bool     `yaml:"exact"`
		FirstTool     string   `yaml:"first-tool"`
		BindContracts bool     `yaml:"bind-contracts"`
	} `yaml:"initial-batch"`
	BindTaskGoalContracts    bool                          `yaml:"bind-task-goal-contracts"`
	NoRedispatchAfterSuccess []string                      `yaml:"no-redispatch-after-success"`
	ForbidContextFiles       bool                          `yaml:"forbid-context-files"`
	TaskGoalInvariants       []agent.TaskGoalInvariant     `yaml:"task-goal-invariants"`
	CapabilityRouting        []agent.CapabilityRoutingRule `yaml:"capability-routing"`
	RequireTaskContract      []string                      `yaml:"require-task-contract"`
	ShareRequestWith         []string                      `yaml:"share-request-with"`
}

type rawReliabilityConfig struct {
	Rollout                           string `yaml:"rollout"`
	MaxDiagnosticTasksWithoutProgress int    `yaml:"max-diagnostic-tasks-without-progress"`
	MaxSameFailureFingerprint         int    `yaml:"max-same-failure-fingerprint"`
	MaxRepairsPerCriterion            int    `yaml:"max-repairs-per-criterion"`
	// MaxSystemicFailureTasks is a pointer so an explicit YAML zero
	// (max-systemic-failure-tasks: 0) is distinguishable from unset and
	// can override the default (3) to disable the feature. Refs:
	// docs/archive/implementation-plans/generic-task-reliability.md §6.2, WP-10
	MaxSystemicFailureTasks *int   `yaml:"max-systemic-failure-tasks"`
	HardEnforcement         *bool  `yaml:"hard-enforcement"`
	WarnOnly                bool   `yaml:"warn-only"`
	VerifierLintMode        string `yaml:"verifier-lint"`
	// No-progress budget pointers (§8.1, WP-12). Pointers so an explicit
	// YAML 0 (disable) is distinguishable from unset (restore default).
	MaxTokensWithoutProgress *int `yaml:"max-tokens-without-progress"`
	MaxTurnsWithoutProgress  *int `yaml:"max-turns-without-progress"`
	MaxTasksWithoutProgress  *int `yaml:"max-tasks-without-progress"`
	// Pointer preserves an explicit zero, which disables the per-attempt
	// circuit breaker for teams that have a justified long-context workflow.
	MaxTokensPerAttempt *int   `yaml:"max-tokens-per-attempt"`
	MaterialReplan      string `yaml:"material-replan"`
}

// rawWorkerMemoryPolicy is the YAML-facing representation of a per-worker
// memory policy. It uses pointer fields and string TTLs so an explicit zero
// is distinguishable from unset, and the YAML decoder never has to parse a
// time.Duration directly.
type rawWorkerMemoryPolicy struct {
	Mode          string `yaml:"mode"`
	AutoRecall    *bool  `yaml:"auto-recall"`
	AutoSave      *bool  `yaml:"auto-save"`
	MaxItems      *int   `yaml:"max-items"`
	MaxTokens     *int   `yaml:"max-tokens"`
	SessionTTL    string `yaml:"session-ttl"`
	PersistentTTL string `yaml:"persistent-ttl"`
}

// isSet returns true when the raw policy has at least one field explicitly
// set in the YAML source.
func (r rawWorkerMemoryPolicy) isSet() bool {
	return r.Mode != "" || r.AutoRecall != nil || r.AutoSave != nil ||
		r.MaxItems != nil || r.MaxTokens != nil || r.SessionTTL != "" || r.PersistentTTL != ""
}

func parseAllowedPaths(raw interface{}) []string {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case string:
		return parseCommaList(v)
	case []interface{}:
		var result []string
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				result = append(result, s)
			}
		}
		return result
	default:
		return nil
	}
}

func parseCommaList(s string) []string {
	if s == "" {
		return nil
	}
	var result []string
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			result = append(result, item)
		}
	}
	return result
}

func anyToStrList(v any) []string {
	if v == nil {
		return nil
	}
	if s, ok := v.(string); ok {
		return parseCommaList(s)
	}
	if slice, ok := v.([]any); ok {
		var result []string
		for _, item := range slice {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	}
	return nil
}

func parseAllowedTools(raw interface{}) []string {
	if raw == nil {
		return nil
	}
	// Support nested structure: tools: allowed: [bash, view]
	if m, ok := raw.(map[string]interface{}); ok {
		if allowed, exists := m["allowed"]; exists {
			return anyToStrList(allowed)
		}
	}
	// Support direct list/string: tools: [bash, view]
	return anyToStrList(raw)
}

func parseDeniedTools(raw interface{}) []string {
	if m, ok := raw.(map[string]interface{}); ok {
		if denied, exists := m["denied"]; exists {
			return anyToStrList(denied)
		}
	}
	return nil
}

// subtractToolNames removes every name in denied from names, preserving
// order. It is the last step of preset/tool resolution so an explicit deny
// always wins, regardless of whether the tool came from an explicit
// allowlist, a preset, or implied-tool expansion (spec.md Specification 01
// §7).
func subtractToolNames(names, denied []string) []string {
	if len(denied) == 0 {
		return dedupeToolNames(names)
	}
	blocked := make(map[string]bool, len(denied))
	for _, name := range denied {
		blocked[strings.TrimSpace(name)] = true
	}
	out := make([]string, 0, len(names))
	for _, name := range dedupeToolNames(names) {
		if !blocked[name] {
			out = append(out, name)
		}
	}
	return out
}

func anyToStr(v any, fallback string) string {
	if v == nil {
		return fallback
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fallback
}

func anyToInt(v any, fallback int) int {
	if v == nil {
		return fallback
	}
	if n, ok := v.(int); ok {
		return n
	}
	if s, ok := v.(string); ok {
		var n int
		if _, err := fmt.Sscanf(s, "%d", &n); err == nil {
			return n
		}
	}
	return fallback
}

func expandAllowedPaths(paths []string) []string {
	var result []string
	for _, p := range paths {
		expanded := os.ExpandEnv(p)
		if strings.HasPrefix(expanded, "~") {
			if home, err := os.UserHomeDir(); err == nil {
				expanded = filepath.Join(home, expanded[1:])
			}
		}
		abs, err := filepath.Abs(expanded)
		if err == nil {
			result = append(result, abs)
		}
	}
	return result
}

func parseSimpleYAML(data string) map[string]string {
	result := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.Index(line, ":")
		if i <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:i])
		val := strings.TrimSpace(line[i+1:])
		if len(val) >= 2 &&
			((val[0] == '"' && val[len(val)-1] == '"') ||
				(val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		result[key] = val
	}
	return result
}

func agentFrontmatterFromSimple(m map[string]string) agentFrontmatter {
	var fm agentFrontmatter
	fm.Name = m["name"]
	fm.Description = m["description"]
	fm.Role = m["role"]
	fm.Tools = m["tools"]
	fm.Skills = m["skills"]
	fm.Model = m["model"]
	fm.Temperature = m["temperature"]
	fm.MaxTokens = m["max-tokens"]
	fm.TopP = m["top-p"]
	fm.TopK = m["top-k"]
	fm.ReasoningEffort = m["reasoning-effort"]
	fm.ProviderURL = m["provider-url"]
	fm.AllowedPaths = m["allowed-paths"]
	fm.RestrictedPath = m["restricted-path"]
	if v := m["no-net"]; v == "true" || v == "yes" || v == "1" {
		fm.NoNet = true
	}
	if v := m["force-mcp"]; v == "true" || v == "yes" || v == "1" {
		fm.ForceMCP = true
	}
	if v := m["timeout"]; v != "" {
		var n int64
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			fm.Timeout = n
		}
	}
	if v := m["max-retries"]; v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n >= 0 {
			fm.MaxRetries = n
		}
	}
	if v := m["max-steps"]; v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			fm.MaxSteps = n
		}
	}
	return fm
}

func parseAgentFile(path string, vars map[string]string) (*agent.AgentDef, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read agent file %s: %w", path, err)
	}
	return parseAgentContent(raw, path, vars)
}

// inferredAgentNamePattern constrains filename-inferred agent names to a
// conservative identifier shape. It does not apply to an explicit `name:`
// frontmatter field, which remains unrestricted for backward compatibility;
// it only governs the fallback used when frontmatter omits (or is absent
// entirely, see parseAgentContent) a name.
var inferredAgentNamePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

// agentFilenameBase returns an agent file's basename without its extension,
// e.g. "coordinator" for ".../coordinator.md".
func agentFilenameBase(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// inferAgentRoleFromFilename infers "coordinator" for coordinator.md and
// "worker" for every other filename. Unlike name inference, this never
// fails: it applies purely from the filename regardless of whether an
// explicit name is also present, so a coordinator.md with an explicit
// `name:` still infers the coordinator role.
func inferAgentRoleFromFilename(path string) string {
	if strings.EqualFold(agentFilenameBase(path), "coordinator") {
		return "coordinator"
	}
	return "worker"
}

// inferAgentNameFromFilename derives an agent's default name from its
// filename. It is only consulted when frontmatter omits (or is absent
// entirely, see parseAgentContent) an explicit name, so an unusable
// filename never blocks a file that already names itself explicitly.
func inferAgentNameFromFilename(path string) (string, error) {
	base := agentFilenameBase(path)
	if !inferredAgentNamePattern.MatchString(base) {
		return "", fmt.Errorf("agent file %s: filename %q cannot be used as an inferred agent name (must start with a letter and contain only letters, digits, '-', or '_'); add an explicit 'name' field in frontmatter", path, base)
	}
	return base, nil
}

// strictAgentFrontmatterKey detects settings the simple YAML parser cannot
// safely preserve after a parse error. A dropped restricted-ssh section would
// widen the agent to the team scope, so it must never fall back.
var strictAgentFrontmatterKey = regexp.MustCompile(`(?m)^[ \t]*["']?(result-contract|worker-workspace|execution-route|result-transport|reasoning-effort-by-model|restricted-ssh)["']?[ \t]*:`)

func parseAgentContent(raw []byte, path string, vars map[string]string) (*agent.AgentDef, error) {
	text := string(raw)

	templated, err := applyTemplate(text, filepath.Base(path), vars)
	if err != nil {
		return nil, fmt.Errorf("template error in agent file %s: %w", path, err)
	}
	text = templated

	inferredRole := inferAgentRoleFromFilename(path)

	var fm agentFrontmatter
	var body string
	if strings.HasPrefix(text, "---\n") {
		rest := text[4:]
		idx := strings.Index(rest, "\n---\n")
		if idx < 0 {
			return nil, fmt.Errorf("agent file %s has malformed frontmatter (missing closing '---')", path)
		}
		strict := strictAgentFrontmatterKey.MatchString(rest[:idx])
		if strict {
			if err := validateResultTransportAuthoring([]byte(rest[:idx]), false); err != nil {
				return nil, fmt.Errorf("agent file %s: %w", path, err)
			}
		}
		if err := yaml.Unmarshal([]byte(rest[:idx]), &fm); err != nil {
			if strict {
				return nil, fmt.Errorf("agent file %s: %w", path, err)
			}
			hulog.Printf("warning: YAML parse failed in %s, using fallback: %v\n", path, err)
			fm = agentFrontmatterFromSimple(yamlutil.ParseSimpleYAML(rest[:idx]))
		}
		body = strings.TrimSpace(rest[idx+5:])
	} else {
		// No frontmatter at all: the whole file is the system prompt, and
		// name/role are inferred entirely from the filename.
		body = strings.TrimSpace(text)
	}

	return normalizeAgentDefinition(fm, body, path, inferredRole)
}

// normalizeAgentDefinition is shared by authored Markdown and manifest composition.
// It does not decode source text or render templates.
func normalizeAgentDefinition(fm agentFrontmatter, body, path, inferredRole string) (*agent.AgentDef, error) {
	reasoningByModel, err := agent.NormalizeReasoningEffortByModel(fm.ReasoningEffortByModel)
	if err != nil {
		return nil, fmt.Errorf("agent file %s: %w", path, err)
	}
	name := fm.Name
	if name == "" {
		inferredName, err := inferAgentNameFromFilename(path)
		if err != nil {
			return nil, err
		}
		name = inferredName
	}
	role := fm.Role
	if role == "" {
		role = inferredRole
	}

	toolsList := parseAllowedTools(fm.Tools)
	deniedList := parseDeniedTools(fm.Tools)
	sideEffect := fm.SideEffect
	if err := agent.ValidateToolRecovery(fm.ToolRecovery); err != nil {
		return nil, fmt.Errorf("agent file %s: %w", path, err)
	}

	if presetName := strings.TrimSpace(fm.Preset); presetName != "" {
		p, ok := preset.Lookup(presetName)
		if !ok {
			return nil, fmt.Errorf("agent file %s: unknown preset %q (available presets: %s)", path, presetName, strings.Join(preset.Names(), ", "))
		}
		// Preset grants merge with (never replace) any explicit allowlist;
		// explicit denial below always wins over what the preset grants.
		toolsList = dedupeToolNames(append(append([]string(nil), p.Tools...), toolsList...))
		if sideEffect == "" {
			sideEffect = string(p.SideEffect)
		}
	}

	skillsList := anyToStrList(fm.Skills)
	expanded := strings.Split(agent.ExpandImpliedTools(strings.Join(toolsList, ",")), ",")
	toolsStr := strings.Join(subtractToolNames(expanded, deniedList), ",")
	skillsStr := strings.Join(skillsList, ",")
	maxRetries := anyToInt(fm.MaxRetries, -1)

	def := &agent.AgentDef{
		Name:           name,
		Description:    fm.Description,
		Tools:          toolsStr,
		Role:           role,
		System:         body,
		Capabilities:   ExtractCapabilitiesFromSystem(body),
		Skills:         skillsStr,
		Guard:          fm.Guard,
		MaxRetries:     maxRetries,
		MaxSteps:       fm.MaxSteps,
		AllowedPaths:   expandAllowedPaths(anyToStrList(fm.AllowedPaths)),
		RestrictedPath: fm.RestrictedPath,
		NoNet:          fm.NoNet,
		ForceMCP:       fm.ForceMCP,
		RestrictedSSH:  fm.RestrictedSSH,
		Shell:          fm.Shell,
		MCPTools:       fm.MCPTools,
		Requirements: agent.ContractRequirements{
			Tools:       append([]string(nil), fm.Requirements.Tools...),
			Model:       fm.Requirements.Model,
			Environment: append([]string(nil), fm.Requirements.Environment...),
			Paths:       expandAllowedPaths(fm.Requirements.Paths),
			Interactive: fm.Requirements.Interactive,
			Network:     fm.Requirements.Network,
			PlanFirst:   fm.Requirements.PlanFirst,
		},
		Generation: agent.GenerationParams{
			Model:           fm.Model,
			Temperature:     fm.Temperature,
			MaxTokens:       fm.MaxTokens,
			TopP:            fm.TopP,
			TopK:            fm.TopK,
			ReasoningEffort: fm.ReasoningEffort,
		},
		ReasoningEffortByModel: reasoningByModel,
		ProviderURL:            fm.ProviderURL,
		ExtraModels:            fm.ExtraModels,
		SideEffect:             sideEffect,
		Recovery:               fm.Recovery,
		SubagentProvider:       fm.SubagentProvider,
		ReconcileTool:          fm.ReconcileTool,
		ToolRecovery:           fm.ToolRecovery,
		MemoryID:               fm.MemoryID,
		ResultContract:         fm.ResultContract.Clone(),
		ResultTransport:        fm.ResultTransport,
		WorkerWorkspace:        fm.WorkerWorkspace.Clone(),
		ExecutionRoute:         strings.TrimSpace(fm.ExecutionRoute),
	}
	if fm.Memory.isSet() {
		def.Memory = resolveWorkerMemoryPolicy(fm.Memory, rawWorkerMemoryPolicy{}, agent.DefaultWorkerMemoryPolicy())
	} else {
		def.Memory = agent.DefaultWorkerMemoryPolicy()
	}
	if fm.Timeout > 0 {
		def.Timeout = fm.Timeout
	}
	if err := validateWorkerMemoryPolicy(def.Memory); err != nil {
		return nil, fmt.Errorf("agent %s: %w", def.Name, err)
	}
	return def, nil
}

// ResolveTeamTemplateVars parses team.yaml/team.yml in teamDir and builds the effective
// template variable map combining team config vars, CLI vars, and built-in TEAM_NAME.
func ResolveTeamTemplateVars(teamDir string, cliVars map[string]string) (map[string]string, error) {
	absDir, err := filepath.Abs(teamDir)
	if err != nil {
		return nil, fmt.Errorf("invalid team directory: %w", err)
	}
	cfg, err := parseTeamYML(absDir, cliVars)
	if err != nil {
		return nil, err
	}
	if cfg.Name == "" {
		cfg.Name = filepath.Base(absDir)
	}
	templateVars, err := resolveTeamManifestTemplateVars(absDir, cliVars)
	if err != nil {
		return nil, err
	}
	if _, ok := templateVars["TEAM_NAME"]; !ok && cfg.Name != "" {
		templateVars["TEAM_NAME"] = cfg.Name
	}
	return templateVars, nil
}

// ValidateAgentFile parses an agent Markdown file through the runtime parser.
// Promotion apply uses it before and after writes to prove frontmatter identity.
func ValidateAgentFile(path string) (*agent.AgentDef, error) {
	return ValidateAgentFileWithVars(path, nil)
}

// ValidateAgentFileWithVars parses an agent Markdown file through the runtime parser with effective template variables.
func ValidateAgentFileWithVars(path string, vars map[string]string) (*agent.AgentDef, error) {
	return parseAgentFile(path, vars)
}

// ValidateAgentContent parses complete agent Markdown without filesystem I/O.
// The logical path is used only for diagnostics and template identity.
func ValidateAgentContent(raw []byte, path string) (*agent.AgentDef, error) {
	return ValidateAgentContentWithVars(raw, path, nil)
}

// ValidateAgentContentWithVars parses complete agent Markdown without filesystem I/O with effective template variables.
func ValidateAgentContentWithVars(raw []byte, path string, vars map[string]string) (*agent.AgentDef, error) {
	return parseAgentContent(raw, path, vars)
}

func ExtractCapabilitiesFromSystem(system string) string {
	if system == "" {
		return ""
	}
	lines := strings.Split(system, "\n")
	var caps []string
	inList := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			inList = false
			continue
		}
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			item := strings.TrimPrefix(strings.TrimPrefix(trimmed, "- "), "* ")
			if len(item) > 3 {
				caps = append(caps, item)
				inList = true
			}
		} else if inList && len(caps) > 0 && len(trimmed) > 3 {
			caps[len(caps)-1] += " " + trimmed
		} else {
			inList = false
		}
	}
	for i := range caps {
		caps[i] = strings.TrimSpace(caps[i])
	}
	if len(caps) == 0 {
		sentences := strings.Split(system, ". ")
		for _, s := range sentences {
			s = strings.TrimSpace(s)
			if len(s) > 10 && len(caps) < 5 {
				caps = append(caps, s)
			}
		}
	}
	var result []string
	seen := map[string]bool{}
	for _, c := range caps {
		lower := strings.ToLower(c)
		if !seen[lower] && len(c) > 5 {
			seen[lower] = true
			result = append(result, c)
		}
	}
	return strings.Join(result, "\n")
}

func parseTeamYML(teamDir string, vars map[string]string) (agent.TeamConfig, error) {
	cfg, _, err := parseTeamYMLWithAuthoring(teamDir, vars)
	return cfg, err
}

func parseTeamYMLWithAuthoring(teamDir string, vars map[string]string) (agent.TeamConfig, DecisionAuthoringMetadata, error) {
	cfg := agent.TeamConfig{
		MaxRounds:     10,
		WorkspaceDir:  "workspace",
		Timeout:       600,
		VerifyTimeout: 120,
		MaxRetries:    2,
		Compaction:    agent.DefaultCompactionPolicy(),
		Reliability:   agent.DefaultReliabilityConfig(),
		Generation: agent.GenerationParams{
			Temperature: agent.DefaultTemperature,
			MaxTokens:   agent.DefaultMaxTokens,
			TopP:        agent.DefaultTopP,
		},
	}

	data, dataFilename, found, err := readTeamManifestSource(teamDir, vars)
	if err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	if !found {
		// team.yml/team.yaml is optional. Return defaults; LoadTeam will
		// fall back to using the directory basename as the team name.
		return cfg, DecisionAuthoringMetadata{}, nil
	}

	yc, _, err := decodeTeamManifestYAML(dataFilename, data)
	if err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	decision, requestContract, authoringMetadata, err := NormalizeDecisionAuthoring(yc.Decision, yc.Request, yc.requestSet, agent.BuiltInDecisionProfileCatalog())
	if err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}

	if yc.Media != nil {
		if _, err := yc.Media.Resolve(); err != nil {
			return cfg, authoringMetadata, err
		}
		cfg.Media = yc.Media.Clone()
	}
	if yc.Name != "" {
		cfg.Name = yc.Name
	}
	if yc.Description != "" {
		cfg.Description = yc.Description
	}
	if yc.MaxRounds > 0 {
		cfg.MaxRounds = yc.MaxRounds
	}
	if yc.MinimumCoordinatorRounds > 0 {
		cfg.MinimumCoordinatorRounds = yc.MinimumCoordinatorRounds
	}
	if yc.Workspace != "" {
		cfg.WorkspaceDir = yc.Workspace
	}
	if yc.Timeout > 0 {
		cfg.Timeout = yc.Timeout
	}
	if yc.VerifyTimeout > 0 {
		cfg.VerifyTimeout = yc.VerifyTimeout
	}
	if yc.MaxRetries != nil {
		cfg.MaxRetries = *yc.MaxRetries
	}
	if yc.AutoReport {
		cfg.AutoReport = true
	}
	if err := validateExecutionReportConfig(yc.ExecutionReport); err != nil {
		return cfg, authoringMetadata, err
	}
	cfg.ExecutionReport = yc.ExecutionReport
	cfg.ResultRepairFallbackModel = yc.ResultRepairFallbackModel
	if yc.AllowFreeTextResults {
		cfg.AllowFreeTextResults = true
	}
	if yc.MaxSteps > 0 {
		cfg.MaxSteps = yc.MaxSteps
	}
	cfg.Generation = agent.GenerationParams{
		Model:           yc.Model,
		ContextWindow:   yc.ContextWindow,
		Temperature:     agent.DefaultTemperature,
		MaxTokens:       agent.DefaultMaxTokens,
		TopP:            agent.DefaultTopP,
		TopK:            yc.TopK,
		ReasoningEffort: yc.ReasoningEffort,
	}
	if yc.WorkerModel != "" {
		cfg.WorkerModel = yc.WorkerModel
	}
	if yc.CoordinatorModel != "" {
		cfg.CoordinatorModel = yc.CoordinatorModel
	}
	if yc.DefaultLLMBackend != "" {
		cfg.DefaultLLMBackend = yc.DefaultLLMBackend
	}
	if yc.MaxTokens != "" {
		cfg.Generation.MaxTokens = yc.MaxTokens
	}
	if yc.Temperature != "" {
		cfg.Generation.Temperature = yc.Temperature
	}
	if yc.TopP != "" {
		cfg.Generation.TopP = yc.TopP
	}
	if yc.Skills != "" {
		cfg.Skills = yc.Skills
	}
	if yc.SkillsExclude != "" {
		cfg.SkillsExclude = yc.SkillsExclude
	}
	if yc.ProviderURL != "" {
		cfg.ProviderURL = yc.ProviderURL
	}
	if yc.ProviderAPIKey != "" {
		cfg.ProviderAPIKey = yc.ProviderAPIKey
	}
	if len(yc.Providers) > 0 {
		cfg.Providers = yc.Providers
	}
	if len(yc.Backends) > 0 {
		cfg.Backends = yc.Backends
	}
	if len(yc.ModelList) > 0 {
		cfg.ModelList = yc.ModelList
	}
	if yc.SidecarModel != "" {
		cfg.SidecarModel = yc.SidecarModel
	}
	if yc.PlanReviewerModel != "" {
		cfg.PlanReviewerModel = yc.PlanReviewerModel
	}
	if yc.GuardModel != "" {
		cfg.GuardModel = yc.GuardModel
	}
	if yc.JudgeModel != "" {
		cfg.JudgeModel = yc.JudgeModel
	}
	if yc.MaxConcurrent > 0 {
		cfg.MaxConcurrent = yc.MaxConcurrent
	}
	if yc.MaxCoordinatorTurns > 0 {
		cfg.MaxCoordinatorTurns = yc.MaxCoordinatorTurns
	}
	if yc.EscalateOnRetry {
		cfg.EscalateOnRetry = true
	}
	if yc.Notify.Enabled() {
		cfg.Notify = yc.Notify
	}
	if paths := parseAllowedPaths(yc.AllowedPaths); len(paths) > 0 {
		cfg.AllowedPaths = expandAllowedPaths(paths)
	}
	if yc.RestrictedPath != "" {
		cfg.RestrictedPath = os.ExpandEnv(yc.RestrictedPath)
		if strings.HasPrefix(cfg.RestrictedPath, "~") {
			if home, err := os.UserHomeDir(); err == nil {
				cfg.RestrictedPath = filepath.Join(home, cfg.RestrictedPath[1:])
			}
		}
	}
	cfg.RequestAcceptance = yc.RequestAcceptance
	if yc.NoNet {
		cfg.NoNet = true
	}
	if yc.ForceMCP {
		cfg.ForceMCP = true
	}
	if yc.RestrictedSSH != nil {
		cp := *yc.RestrictedSSH
		cfg.RestrictedSSH = &cp
	}
	if yc.ProjectContext {
		cfg.ProjectContext = true
	}
	if yc.StallThreshold != "" {
		cfg.StallThreshold = yc.StallThreshold
	}
	if yc.Unattended {
		cfg.Unattended = true
	}
	if yc.AutoApprove {
		cfg.AutoApprove = true
	}
	if yc.MaxWallClock > 0 {
		cfg.MaxWallClock = yc.MaxWallClock
	}
	if yc.MaxTotalTokens > 0 {
		cfg.MaxTotalTokens = yc.MaxTotalTokens
	}
	cfg.CostPolicy, err = cost.ResolveRunPolicy(yc.Cost)
	if err != nil {
		return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid cost policy: %w", err)
	}
	if yc.Acceptance != nil {
		switch v := yc.Acceptance.(type) {
		case string:
			if v != "" {
				cfg.Acceptance = v
				cfg.AcceptanceSpec = &agent.AcceptanceSpec{Commands: []string{v}}
			} else {
				cfg.AcceptanceSpec = &agent.AcceptanceSpec{}
			}
		case map[string]interface{}, map[interface{}]interface{}:
			rawBytes, err := yaml.Marshal(v)
			if err != nil {
				return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("failed to marshal acceptance config: %w", err)
			}
			var spec agent.AcceptanceSpec
			dec := yaml.NewDecoder(bytes.NewReader(rawBytes))
			dec.KnownFields(true)
			if err := dec.Decode(&spec); err != nil {
				return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid acceptance spec format: %w", err)
			}
			cfg.AcceptanceSpec = &spec
			if spec.Mode != "" {
				switch strings.ToLower(strings.TrimSpace(spec.Mode)) {
				case string(AcceptanceAdvisory), string(AcceptanceBlocking):
					cfg.AcceptanceMode = strings.ToLower(strings.TrimSpace(spec.Mode))
				default:
					mode, err := ParseGoalMode(spec.Mode)
					if err != nil {
						return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid acceptance goal mode: %w", err)
					}
					// An explicit team-level goal-mode remains authoritative; otherwise
					// preserve the mode embedded in the acceptance contract.
					if cfg.GoalMode == "" {
						cfg.GoalMode = string(mode)
					}
				}
			}
			if len(spec.Commands) > 0 {
				cfg.Acceptance = spec.Commands[0]
			}
		default:
			return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("unsupported acceptance config type: %T", v)
		}
	}
	if yc.Rollback != "" {
		cfg.Rollback = yc.Rollback
	}
	if yc.ExecutionProfile != "" {
		cfg.ExecutionProfile = yc.ExecutionProfile
	}
	if yc.GoalMode != "" {
		gm, err := ParseGoalMode(yc.GoalMode)
		if err != nil {
			return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid team configuration: %w", err)
		}
		cfg.GoalMode = string(gm)
	}
	if yc.WorkerMemory.isSet() {
		cfg.WorkerMemory = resolveWorkerMemoryPolicy(yc.WorkerMemory, rawWorkerMemoryPolicy{}, agent.DefaultWorkerMemoryPolicy())
		if err := validateWorkerMemoryPolicy(cfg.WorkerMemory); err != nil {
			return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid worker-memory config: %w", err)
		}
	} else {
		cfg.WorkerMemory = agent.DefaultWorkerMemoryPolicy()
	}
	cfg.ResultTransport = yc.ResultTransport
	cfg.CollectorResponseChannel = yc.CollectorResponseChannel
	cfg.WorkerWorkspace = yc.WorkerWorkspace.Clone()
	cfg.ExecutionRoute = strings.TrimSpace(yc.ExecutionRoute)
	cfg.ContextRouting = yc.ContextRouting
	if err := cfg.ContextRouting.Validate(); err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	cfg.MemoryLearning, err = resolveMemoryLearningPolicy(yc.MemoryLearning)
	if err != nil {
		return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid memory-learning config: %w", err)
	}
	if err := validateMemoryLearningPolicy(cfg.MemoryLearning); err != nil {
		return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid memory-learning config: %w", err)
	}
	effectiveGoalMode, err := ResolveEffectiveGoalMode(cfg.GoalMode, cfg.ExecutionProfile)
	if err != nil {
		return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid effective goal mode: %w", err)
	}
	if err := validateAcceptanceWithRequest(cfg.AcceptanceSpec, string(effectiveGoalMode), cfg.RequestAcceptance); err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	cfg.Reliability = agent.DefaultReliabilityConfig()
	if strings.TrimSpace(yc.Reliability.Rollout) != "" {
		cfg.Reliability.Rollout = strings.TrimSpace(yc.Reliability.Rollout)
	}
	if yc.Reliability.MaxDiagnosticTasksWithoutProgress > 0 {
		cfg.Reliability.MaxDiagnosticTasksWithoutProgress = yc.Reliability.MaxDiagnosticTasksWithoutProgress
	}
	if yc.Reliability.MaxSameFailureFingerprint > 0 {
		cfg.Reliability.MaxSameFailureFingerprint = yc.Reliability.MaxSameFailureFingerprint
	}
	if yc.Reliability.MaxRepairsPerCriterion > 0 {
		cfg.Reliability.MaxRepairsPerCriterion = yc.Reliability.MaxRepairsPerCriterion
	}
	if yc.Reliability.MaxSystemicFailureTasks != nil {
		// An explicit YAML value (including 0) overrides the default.
		// 0 disables systemic counting entirely. MaxSystemicFailureTasksSet
		// records that the value was explicitly set so reliabilityConfig()
		// honors the zero override instead of restoring the default. Refs:
		// docs/archive/implementation-plans/generic-task-reliability.md §6.2, WP-10
		cfg.Reliability.MaxSystemicFailureTasks = *yc.Reliability.MaxSystemicFailureTasks
		cfg.Reliability.MaxSystemicFailureTasksSet = true
	}
	// No-progress budget (§8.1, WP-12): explicit value (including 0 to
	// disable one counter) overrides the default; unset restores the
	// default. Mirrors the MaxSystemicFailureTasks pointer pattern.
	if yc.Reliability.MaxTokensWithoutProgress != nil {
		cfg.Reliability.MaxTokensWithoutProgress = *yc.Reliability.MaxTokensWithoutProgress
		cfg.Reliability.MaxTokensWithoutProgressSet = true
	}
	if yc.Reliability.MaxTurnsWithoutProgress != nil {
		cfg.Reliability.MaxTurnsWithoutProgress = *yc.Reliability.MaxTurnsWithoutProgress
		cfg.Reliability.MaxTurnsWithoutProgressSet = true
	}
	if yc.Reliability.MaxTasksWithoutProgress != nil {
		cfg.Reliability.MaxTasksWithoutProgress = *yc.Reliability.MaxTasksWithoutProgress
		cfg.Reliability.MaxTasksWithoutProgressSet = true
	}
	if yc.Reliability.MaxTokensPerAttempt != nil {
		cfg.Reliability.MaxTokensPerAttempt = *yc.Reliability.MaxTokensPerAttempt
		cfg.Reliability.MaxTokensPerAttemptSet = true
	}
	if yc.Reliability.WarnOnly {
		cfg.Reliability.WarnOnly = true
		cfg.Reliability.HardEnforcement = false
	} else if yc.Reliability.HardEnforcement != nil {
		cfg.Reliability.HardEnforcement = *yc.Reliability.HardEnforcement
		cfg.Reliability.WarnOnly = !cfg.Reliability.HardEnforcement
	}
	cfg.Reliability.VerifierLintMode = agent.NormalizeVerifierLintMode(yc.Reliability.VerifierLintMode)
	// Unset stays empty, which means warn, so a team that does not set it
	// keeps an unchanged configuration.
	if raw := strings.TrimSpace(yc.Reliability.MaterialReplan); raw != "" {
		materialReplan, ok := agent.NormalizeMaterialReplanMode(raw)
		if !ok {
			return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("reliability.material-replan must be warn, enforce, or off, got %q", raw)
		}
		cfg.Reliability.MaterialReplan = materialReplan
	}
	if yc.Shell != "" {
		cfg.Shell = yc.Shell
	}
	if len(yc.Vars) > 0 {
		cfg.Vars = yc.Vars
	}
	cfg.DeprecatedVars = yc.DeprecatedVars
	if yc.WorkerContextSize > 0 {
		cfg.WorkerContextSize = yc.WorkerContextSize
	}
	if policy, err := yc.Compaction.apply(cfg.Compaction); err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	} else {
		cfg.Compaction = policy
	}
	if policy, err := yc.ContextArtifacts.resolve(); err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	} else {
		cfg.ContextArtifacts = policy
	}
	if tools := parseAllowedTools(yc.ToolsAllowed); len(tools) > 0 {
		cfg.ToolsAllowed = strings.Split(agent.ExpandImpliedTools(strings.Join(tools, ",")), ",")
	}
	if tools := parseDeniedTools(yc.ToolsAllowed); len(tools) > 0 {
		cfg.ToolsDenied = tools
	}
	cfg.Requirements = agent.ContractRequirements{
		Tools:       append([]string(nil), yc.Requirements.Tools...),
		Model:       yc.Requirements.Model,
		Environment: append([]string(nil), yc.Requirements.Environment...),
		Paths:       expandAllowedPaths(yc.Requirements.Paths),
		Interactive: yc.Requirements.Interactive,
		Network:     yc.Requirements.Network,
		PlanFirst:   yc.Requirements.PlanFirst,
	}
	if len(yc.Delegation.AllowedWorkers) > 0 {
		cfg.Delegation.AllowedWorkers = yc.Delegation.AllowedWorkers
	}
	if len(yc.Delegation.InitialBatch.Agents) > 0 {
		cfg.Delegation.InitialBatch = yc.Delegation.InitialBatch.Agents
		cfg.Delegation.RequireExactInitialBatch = yc.Delegation.InitialBatch.Exact
	}
	if yc.Delegation.InitialBatch.FirstTool != "" {
		cfg.Delegation.InitialCoordinatorTool = yc.Delegation.InitialBatch.FirstTool
	}
	if yc.Delegation.InitialBatch.BindContracts {
		cfg.Delegation.BindInitialTaskContracts = true
	}
	if yc.Delegation.BindTaskGoalContracts {
		cfg.Delegation.BindTaskGoalContracts = true
	}
	if plan := yc.Delegation.PlanDispatch; plan != nil {
		roles := []string{plan.Parser, plan.Executor, plan.Verifier}
		for i, role := range roles {
			if role == "" || role != strings.ToLower(strings.TrimSpace(role)) || slices.Contains(roles[:i], role) {
				return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("delegation.plan-dispatch requires three distinct canonical worker names")
			}
		}
		cfg.Delegation.PlanDispatch = plan
	}
	if len(yc.Delegation.NoRedispatchAfterSuccess) > 0 {
		cfg.Delegation.NoRedispatchAfterSuccess = yc.Delegation.NoRedispatchAfterSuccess
	}
	if yc.Delegation.ForbidContextFiles {
		cfg.Delegation.ForbidContextFiles = true
	}
	if len(yc.Delegation.TaskGoalInvariants) > 0 {
		cfg.Delegation.TaskGoalInvariants = yc.Delegation.TaskGoalInvariants
	}
	for i, rule := range yc.Delegation.CapabilityRouting {
		if strings.TrimSpace(rule.ContractID) == "" {
			return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("delegation.capability-routing[%d].contract-id must not be empty", i)
		}
		if strings.TrimSpace(rule.RequiredCapability) == "" {
			return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("delegation.capability-routing[%d].required-capability must not be empty", i)
		}
	}
	if len(yc.Delegation.CapabilityRouting) > 0 {
		cfg.Delegation.CapabilityRouting = yc.Delegation.CapabilityRouting
	}
	if len(yc.Delegation.RequireTaskContract) > 0 {
		cfg.Delegation.RequireTaskContract = yc.Delegation.RequireTaskContract
	}
	if len(yc.Delegation.ShareRequestWith) > 0 {
		cfg.Delegation.ShareRequestWith = yc.Delegation.ShareRequestWith
	}
	if len(yc.Preflight) > 0 {
		cfg.Preflight = yc.Preflight
	}
	if len(yc.RequiredResources) > 0 {
		if err := agent.ValidateRequiredResources(yc.RequiredResources); err != nil {
			return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("invalid team config: %w", err)
		}
		cfg.RequiredResources = yc.RequiredResources
	}
	if len(yc.Workflow.Phases) > 0 {
		cfg.Workflow = agent.WorkflowConfig{Phases: append([]string(nil), yc.Workflow.Phases...)}
		cfg.Policies = yc.Policies
		cfg.Capabilities = agent.CapabilityConfig{Required: append([]string(nil), yc.Capabilities.Required...)}
		cfg.Verification = yc.Verification
		cfg.Retry = yc.Retry
	}
	// Decision profiles are independent of the optional phase workflow. The
	// authoring normalizer has already validated and materialized this config;
	// an absent block leaves it at the reserved "off" profile.
	cfg.Decision = decision
	shared, err := control.NormalizeTransport(yc.DecisionRuntime.WithSource("team"), yc.ControlDecisions, "team")
	if err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	if yc.ControlDecisions.HasTransport() {
		authoringMetadata.DeprecatedControlTransport = true
		hulog.Println("warning: team control-decisions transport is deprecated; use decision-runtime")
	}
	if _, err := catalog.New(yc.DecisionPrimitives, catalog.ValidationOnly(), catalog.WithRuntimeConfig(shared), catalog.AllowInheritedTransport()); err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	cfg.DecisionRuntime = shared
	cfg.DecisionPrimitives = yc.DecisionPrimitives
	if err := yc.ControlDecisions.Validate(); err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	cfg.ControlDecisions = yc.ControlDecisions.PolicyOnly().WithSource("team")
	if err := yc.SemanticRetrieval.Validate(); err != nil {
		return cfg, DecisionAuthoringMetadata{}, err
	}
	cfg.SemanticRetrieval = yc.SemanticRetrieval.Clone()
	if yc.Belief != nil {
		cfg.Belief = new(*yc.Belief)
	}
	if yc.DiagnosticLoop != nil {
		cfg.DiagnosticLoop = new(*yc.DiagnosticLoop)
	}
	cfg.RequestContract = requestContract

	// Capability-aware routing (plan.md Stage 8) is independent of the
	// optional phase workflow and of decision profiles: a team may declare
	// maintainer-authored capabilities without adopting either.
	if len(yc.CapabilityRegistry) > 0 {
		for agentName, decls := range yc.CapabilityRegistry {
			for i, decl := range decls {
				if err := decl.Validate(); err != nil {
					return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("capability-registry.%s[%d]: %w", agentName, i, err)
				}
			}
		}
		cfg.CapabilityRegistry = yc.CapabilityRegistry
	}

	// Routing-policy scoring weights (spec.md v2 §12) are likewise
	// independent of decision profiles: they configure how
	// CapabilityRegistry ranks candidates, not whether any role uses it.
	if err := yc.RoutingPolicy.Scoring.Weights.Validate(); err != nil {
		return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("routing-policy.scoring.weights: %w", err)
	}
	cfg.RoutingPolicy = yc.RoutingPolicy

	// Action providers are configured outside the workflow block so static
	// validation sees them in every team shape. Running an action still needs
	// an enabled phase workflow, or an action catalog in a team without phases.
	if len(yc.ActionProviders) > 0 {
		cfg.ActionProviders = make(map[string]agent.ActionProviderConfig, len(yc.ActionProviders))
		for capability, provider := range yc.ActionProviders {
			cfg.ActionProviders[capability] = agent.ActionProviderConfig{
				Runtime: provider.Runtime, Source: provider.Source, Mode: provider.Mode,
				Command: append([]string(nil), provider.Command...), Dir: provider.Dir,
				Server: provider.Server, Tool: provider.Tool, Timeout: provider.Timeout,
			}
		}
	}

	cfg.SubagentProviderDefault = strings.ToLower(strings.TrimSpace(yc.SubagentProviderDefault))
	// The reserved "hufu-local" provider is always the built-in local
	// SubagentProvider; a team must not shadow it with its own external
	// provider configuration (docs/architecture/execution-runtime.md).
	if len(yc.SubagentProviders) > 0 {
		cfg.SubagentProviders = make(map[string]agent.SubagentProviderConfig, len(yc.SubagentProviders))
		for name, provider := range yc.SubagentProviders {
			normalized := strings.ToLower(strings.TrimSpace(name))
			if normalized == localSubagentProviderName {
				return cfg, DecisionAuthoringMetadata{}, fmt.Errorf("subagent-providers: %q is a reserved provider name and cannot be overridden", name)
			}
			cfg.SubagentProviders[normalized] = agent.SubagentProviderConfig{
				Type: provider.Type, Command: append([]string(nil), provider.Command...), Protocol: provider.Protocol,
				StartupTimeout: provider.StartupTimeout, InterruptGrace: provider.InterruptGrace, ShutdownGrace: provider.ShutdownGrace,
				MaxEventBytes: provider.MaxEventBytes, MaxTranscriptBytes: provider.MaxTranscriptBytes,
				ExecutionWorld: provider.ExecutionWorld, InheritEnv: append([]string(nil), provider.InheritEnv...),
				MaxConcurrent: provider.MaxConcurrent,
			}
		}
	}

	return cfg, authoringMetadata, nil
}

func resolveMemoryLearningPolicy(raw rawMemoryLearningPolicy) (agent.MemoryLearningPolicy, error) {
	p := agent.DefaultMemoryLearningPolicy()
	if raw.Mode != "" {
		p.Mode = agent.MemoryLearningMode(strings.TrimSpace(raw.Mode))
	}
	if raw.PolicyVersion != "" {
		p.PolicyVersion = strings.TrimSpace(raw.PolicyVersion)
	}
	if raw.PriorAlpha != nil {
		p.PriorAlpha = *raw.PriorAlpha
	}
	if raw.PriorBeta != nil {
		p.PriorBeta = *raw.PriorBeta
	}
	if raw.UtilityPercentile != nil {
		p.UtilityPercentile = *raw.UtilityPercentile
	}
	if raw.MaxCreditPerSignal != nil {
		p.MaxCreditPerSignal = *raw.MaxCreditPerSignal
	}
	if raw.MinConfirmedSupport != nil {
		p.MinConfirmedSupport = *raw.MinConfirmedSupport
	}
	if raw.MinIndependentTasks != nil {
		p.MinIndependentTasks = *raw.MinIndependentTasks
	}
	if raw.MaxHarmRate != nil {
		p.MaxHarmRate = *raw.MaxHarmRate
	}
	if raw.StaleAfter != "" {
		staleAfter, err := time.ParseDuration(strings.TrimSpace(raw.StaleAfter))
		if err != nil {
			return agent.MemoryLearningPolicy{}, fmt.Errorf("stale-after: %w", err)
		}
		p.StaleAfter = staleAfter
	}
	return p, nil
}

func validateMemoryLearningPolicy(p agent.MemoryLearningPolicy) error {
	switch p.Mode {
	case agent.MemoryLearningOff, agent.MemoryLearningObserve, agent.MemoryLearningShadow, agent.MemoryLearningActive:
	default:
		return fmt.Errorf("mode %q must be off, observe, shadow, or active", p.Mode)
	}
	if p.PolicyVersion == "" {
		return errors.New("policy-version must not be empty")
	}
	if p.PriorAlpha <= 0 || p.PriorBeta <= 0 {
		return errors.New("prior-alpha and prior-beta must be positive")
	}
	if p.UtilityPercentile <= 0 || p.UtilityPercentile >= 1 {
		return errors.New("utility-percentile must be between 0 and 1")
	}
	if p.MaxCreditPerSignal <= 0 {
		return errors.New("max-credit-per-signal must be positive")
	}
	if p.MinConfirmedSupport < 0 || p.MinIndependentTasks < 0 {
		return errors.New("support thresholds must be non-negative")
	}
	if p.MaxHarmRate < 0 || p.MaxHarmRate > 1 {
		return errors.New("max-harm-rate must be between 0 and 1")
	}
	if p.StaleAfter < 0 {
		return errors.New("stale-after must be non-negative")
	}
	return nil
}

// loadTeamContractTasks reads optional static task contracts from team YAML.
// A team may opt in to binding the initial batch or goal-selected later tasks;
// otherwise these remain available only to preflight tooling.
// loadTeamContractTasks re-reads and re-decodes team.yml/team.yaml
// (readTeamManifestSource + decodeTeamManifestYAML — the same envelope-aware
// pipeline parseTeamYML uses) to recover the authored Tasks contract.
// agent.TeamConfig has no Tasks field, so parseTeamYML's own decode result
// is not reused here; the redundant decode is cheap and this function is
// only ever reached once parseTeamYML has already validated the same file
// successfully. Using decodeTeamManifestYAML (rather than re-implementing a
// second, envelope-unaware raw decode) is what makes a hufu.io/v1alpha1
// team's `spec.tasks:` resolve at all: a bespoke top-level-only decode here
// would silently see no `tasks:` key and return an empty contract.
func loadTeamContractTasks(teamDir string, vars map[string]string) ([]TaskDef, error) {
	data, filename, found, err := readTeamManifestSource(teamDir, vars)
	if err != nil {
		return nil, fmt.Errorf("read team task contracts: %w", err)
	}
	if !found {
		return nil, nil
	}
	yc, _, err := decodeTeamManifestYAML(filename, data)
	if err != nil {
		return nil, fmt.Errorf("parse team task contracts: %w", err)
	}
	return yc.Contracts, nil
}

// LoadRunInputDefinitions reads and validates a team's typed run-input
// contract without constructing a session or creating workspace state.
func LoadRunInputDefinitions(teamDir string, vars map[string]string) ([]RunInputDefinition, error) {
	data, filename, found, err := readTeamManifestSource(teamDir, vars)
	if err != nil {
		return nil, fmt.Errorf("read team run inputs: %w", err)
	}
	if !found {
		return nil, nil
	}
	yc, _, err := decodeTeamManifestYAML(filename, data)
	if err != nil {
		return nil, fmt.Errorf("parse team run inputs: %w", err)
	}
	definitions, err := normalizeRunInputDefinitions(yc.Inputs)
	if err != nil {
		return nil, fmt.Errorf("invalid team run inputs: %w", err)
	}
	return definitions, nil
}

func loadTeamMCPServers(teamDir string, vars map[string]string) (map[string]mcp.MCPServerConfig, error) {
	data, filename, found, err := readTeamManifestSource(teamDir, vars)
	if err != nil {
		return nil, fmt.Errorf("read team MCP declarations: %w", err)
	}
	if !found {
		return map[string]mcp.MCPServerConfig{}, nil
	}
	yc, _, err := decodeTeamManifestYAML(filename, data)
	if err != nil {
		return nil, fmt.Errorf("parse team MCP declarations: %w", err)
	}
	servers := make(map[string]mcp.MCPServerConfig, len(yc.MCPServers))
	for name, raw := range yc.MCPServers {
		encoded, err := yaml.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("encode MCP server %q: %w", name, err)
		}
		var cfg mcp.MCPServerConfig
		if err := yaml.Unmarshal(encoded, &cfg); err != nil {
			return nil, fmt.Errorf("decode MCP server %q: %w", name, err)
		}
		if err := mcp.ValidateWorkerToolPolicies(cfg); err != nil {
			return nil, fmt.Errorf("MCP server %q: %w", name, err)
		}
		servers[name] = cfg
	}
	return servers, nil
}

func LoadTeam(teamDir string, vars map[string]string, forcedSkills []string, registry *ProviderRegistry) (*TeamSession, error) {
	return loadTeamWithMode(teamDir, vars, forcedSkills, registry, TeamCompileRuntime, nil)
}

func loadTeamWithMode(teamDir string, vars map[string]string, forcedSkills []string, registry *ProviderRegistry, mode TeamCompileMode, diagnostics *[]ContractFinding) (*TeamSession, error) {
	return loadTeamWithOptions(teamDir, vars, forcedSkills, registry, mode, diagnostics, TeamLoadOptions{})
}

func loadTeamWithOptions(teamDir string, vars map[string]string, forcedSkills []string, registry *ProviderRegistry, mode TeamCompileMode, diagnostics *[]ContractFinding, options TeamLoadOptions) (*TeamSession, error) {
	absDir, err := filepath.Abs(teamDir)
	if err != nil {
		return nil, fmt.Errorf("invalid team directory: %w", err)
	}

	cfg, authoringMetadata, err := parseTeamYMLWithAuthoring(absDir, vars)
	if err != nil {
		return nil, err
	}
	effectiveGoalMode, err := ResolveEffectiveGoalMode(cfg.GoalMode, cfg.ExecutionProfile)
	if err != nil {
		return nil, fmt.Errorf("invalid effective goal mode: %w", err)
	}
	if err := validateAcceptanceWithRequest(cfg.AcceptanceSpec, string(effectiveGoalMode), cfg.RequestAcceptance); err != nil {
		return nil, err
	}
	if cfg.Name == "" {
		cfg.Name = filepath.Base(absDir)
	}
	invariantCatalog, err := loadInvariantCatalog(absDir)
	if err != nil {
		return nil, err
	}
	contractTasks, err := loadTeamContractTasks(absDir, vars)
	if err != nil {
		return nil, err
	}
	runInputDefinitions, err := LoadRunInputDefinitions(absDir, vars)
	if err != nil {
		return nil, err
	}
	mcpServers, err := loadTeamMCPServers(absDir, vars)
	if err != nil {
		return nil, err
	}

	// Build the same flattened, bounded template-variable map used to render
	// the manifest. Caller variables remain authoritative over team defaults.
	templateVars, err := resolveTeamManifestTemplateVars(absDir, vars)
	if err != nil {
		return nil, err
	}

	var workspace string
	if filepath.IsAbs(cfg.WorkspaceDir) {
		workspace = cfg.WorkspaceDir
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("failed to get working directory: %w", err)
		}
		workspace = filepath.Join(cwd, cfg.WorkspaceDir)
	}
	effectiveRegistry, err := registry.Clone()
	if err != nil {
		return nil, fmt.Errorf("initialize action provider registry: %w", err)
	}
	if err := registerConfiguredActionProviders(effectiveRegistry, cfg.ActionProviders, absDir, mcpServers); err != nil {
		return nil, err
	}
	session := &TeamSession{
		Config:              cfg,
		DecisionAuthoring:   authoringMetadata,
		Dir:                 absDir,
		Workspace:           workspace,
		Agents:              make(map[string]*agent.AgentDef),
		MCPServers:          mcpServers,
		ContractTasks:       contractTasks,
		RunInputDefinitions: runInputDefinitions,
		InvariantCatalog:    cloneInvariantCatalog(invariantCatalog),
		ProviderRegistry:    effectiveRegistry,
	}

	// Inject built-in vars BEFORE loading agents
	if _, ok := templateVars["TEAM_NAME"]; !ok && cfg.Name != "" {
		templateVars["TEAM_NAME"] = cfg.Name
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read team directory: %w", err)
	}

	type agentIdentityOwner struct {
		def  *agent.AgentDef
		path string
	}
	lintIdentityCollision := errors.New("lint agent identity collision")
	identityOwners := make(map[string]agentIdentityOwner)
	var coordinatorPath string
	registerCoordinator := func(def *agent.AgentDef, path string) error {
		if def.Role != "coordinator" {
			return nil
		}
		if coordinatorPath != "" {
			err := fmt.Errorf("team has more than one coordinator agent: %s and %s both resolve to role \"coordinator\"", coordinatorPath, path)
			if mode == TeamCompileLint {
				*diagnostics = append(*diagnostics, ContractFinding{
					Severity: FindingSeverityError, Code: FindingMultipleCoordinators,
					Field:   fmt.Sprintf("agents.%s.role", normalizedName(def.FileAlias)),
					Message: fmt.Sprintf("team has more than one coordinator agent: %s and %s", filepath.Base(coordinatorPath), filepath.Base(path)),
				})
				return nil
			}
			return err
		}
		coordinatorPath = path
		return nil
	}
	registerIdentity := func(identity string, def *agent.AgentDef, path string) error {
		key := normalizedName(identity)
		if key == "helper" {
			err := fmt.Errorf("agent identity %q is reserved by the built-in Helper (agent %q from %s)", identity, def.Name, path)
			if mode == TeamCompileLint {
				*diagnostics = append(*diagnostics, ContractFinding{
					Severity: FindingSeverityError, Code: FindingDuplicateAgent,
					Field:   fmt.Sprintf("agents.%s.name", normalizedName(def.FileAlias)),
					Message: fmt.Sprintf("agent identity %q is reserved by the built-in Helper (agent %q from %s)", identity, def.Name, filepath.Base(path)),
				})
				return lintIdentityCollision
			}
			return err
		}
		if previous, exists := identityOwners[key]; exists && previous.def != def {
			err := fmt.Errorf("agent identity collision for %q: agent %q from %s conflicts with agent %q from %s", key, previous.def.Name, previous.path, def.Name, path)
			if mode == TeamCompileLint {
				*diagnostics = append(*diagnostics, ContractFinding{
					Severity: FindingSeverityError, Code: FindingDuplicateAgent,
					Field:   fmt.Sprintf("agents.%s.name", normalizedName(def.FileAlias)),
					Message: fmt.Sprintf("agent identity collision for %q: agent %q from %s conflicts with agent %q from %s", key, previous.def.Name, filepath.Base(previous.path), def.Name, filepath.Base(path)),
				})
				return lintIdentityCollision
			}
			return err
		}
		identityOwners[key] = agentIdentityOwner{def: def, path: path}
		return nil
	}
	candidates, err := loadTeamComposition(absDir, vars)
	if err != nil {
		return nil, err
	}
	session.compositionSources = make(map[string]compositionAgentSource)
	for _, entry := range entries {
		// README.md is excluded, not just any frontmatter-less .md: a file
		// with no frontmatter is deliberately still a valid minimal agent
		// (name/role inferred from the filename, whole body as the system
		// prompt — see parseAgentContent), a real feature this must not
		// break. README.md is the one filename with unambiguous
		// documentation-not-agent intent by convention, so it is the only
		// name excluded here rather than skipping every frontmatter-less
		// file.
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") || strings.EqualFold(entry.Name(), "README.md") {
			continue
		}
		path := filepath.Join(absDir, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil || resolved == path {
				continue
			}
		}
		def, err := parseAgentFile(path, templateVars)
		if err != nil {
			return nil, err
		}
		if def == nil {
			continue
		}
		fileAlias := strings.TrimSuffix(entry.Name(), ".md")
		def.FileAlias = fileAlias
		candidates = append(candidates, compositionAgentCandidate{def: def, path: path})
	}
	validCandidates := make([]compositionAgentCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		def, path := candidate.def, candidate.path
		fileAlias := def.FileAlias
		if err := registerIdentity(fileAlias, def, path); err != nil {
			if mode == TeamCompileLint && errors.Is(err, lintIdentityCollision) {
				continue
			}
			return nil, err
		}
		if err := registerIdentity(def.Name, def, path); err != nil {
			if mode == TeamCompileLint && errors.Is(err, lintIdentityCollision) {
				continue
			}
			return nil, err
		}
		if err := registerCoordinator(def, path); err != nil {
			return nil, err
		}
		validCandidates = append(validCandidates, candidate)
	}
	for _, candidate := range validCandidates {
		def := candidate.def
		fileAlias := def.FileAlias

		fileKey := normalizedName(fileAlias)
		nameKey := normalizedName(def.Name)
		if _, exists := session.Agents[fileKey]; !exists {
			session.Agents[fileKey] = def
		}
		if nameKey != fileKey {
			if _, exists := session.Agents[nameKey]; !exists {
				session.Agents[nameKey] = def
			}
		}
		if candidate.source != nil {
			session.compositionSources[normalizedName(fileAlias)] = *candidate.source
		}
	}

	if mode == TeamCompileLint && coordinatorPath == "" {
		*diagnostics = append(*diagnostics, ContractFinding{
			Severity: FindingSeverityInfo, Code: FindingMissingCoordinator, Field: "agents",
			Message: "team has no authored coordinator; runtime uses existing role/name selection or the built-in coordinator",
			Hint:    "add coordinator.md only if a custom coordinator is needed",
		})
	}

	builtInHelper := &agent.AgentDef{
		Name:        "Helper",
		FileAlias:   "helper",
		Description: "Versatile worker for text processing, string comparison, file I/O, calculations, and miscellaneous tasks",
		Role:        "worker",
		Tools:       "view,write,edit,multiedit,grep,glob,ls,random,math",
		System:      "You are a versatile helper agent. You handle text processing, string comparisons, file reading/writing, mathematical calculations via the math tool, and miscellaneous tasks that don't require specialized domain knowledge. Be thorough and precise.",
		MaxRetries:  -1,
		Generation:  cfg.Generation,
		ProviderURL: cfg.ProviderURL,
		Memory:      agent.WorkerMemoryPolicy{Mode: agent.WorkerMemoryOff},
	}
	session.Agents["helper"] = builtInHelper

	if len(session.Agents) == 0 {
		return nil, fmt.Errorf("no valid agent .md files found in %s", absDir)
	}
	if err := attachActionCatalog(session, absDir, vars); err != nil {
		return nil, err
	}
	if err := validateRuntimeWorkflowTeam(session, effectiveRegistry); err != nil {
		return nil, err
	}
	loadFindings := append(ValidateTeamTaskContracts(session), ValidateTeamPolicyContracts(session)...)
	if mode == TeamCompileLint {
		*diagnostics = append(*diagnostics, loadFindings...)
		if err := pruneInvalidActionCatalogEntries(session, loadFindings); err != nil {
			return nil, err
		}
	} else if messages := sortedContractFindingMessages(loadFindings); len(messages) > 0 {
		return nil, fmt.Errorf("team contract validation failed: %s", strings.Join(messages, "; "))
	}

	// Resolve per-worker memory: apply team defaults to agents that didn't
	// override, normalize memory-id (fallback to agent name), and detect
	// duplicate memory-ids within the same team.
	if err := resolveAndValidateWorkerMemory(session); err != nil {
		return nil, err
	}
	if err := compileTeamResultContracts(session); err != nil {
		return nil, err
	}
	if err := compileTeamBelief(session); err != nil {
		return nil, err
	}
	if err := compileTeamDiagnosticLoop(session); err != nil {
		return nil, err
	}
	if err := validateTeamWorkerWorkspaces(session); err != nil {
		return nil, err
	}
	if err := validateExecutionRouteReferences(session); err != nil {
		return nil, err
	}

	// Inject built-in vars AFTER agents loaded (AGENT_COUNT, AGENT_NAMES)
	workerNames := make([]string, 0)
	seenWorkers := make(map[*agent.AgentDef]bool)
	for _, def := range session.Agents {
		if len(session.compositionSources) > 0 && seenWorkers[def] {
			continue
		}
		seenWorkers[def] = true
		if def.Role != "orchestrator" && def.Role != "coordinator" {
			workerNames = append(workerNames, def.Name)
		}
	}
	slices.Sort(workerNames)
	if _, ok := templateVars["AGENT_COUNT"]; !ok {
		templateVars["AGENT_COUNT"] = fmt.Sprintf("%d", len(workerNames))
	}
	if _, ok := templateVars["AGENT_NAMES"]; !ok {
		templateVars["AGENT_NAMES"] = strings.Join(workerNames, ", ")
	}
	// Store template vars in session config for later use
	interfaceVars := make(map[string]interface{})
	for k, v := range templateVars {
		interfaceVars[k] = v
	}
	// session.Config was captured by value at session creation, so mutating
	// cfg.Vars here would leave session.Config.Vars as the pre-population
	// empty map. Mutate the session copy directly so readers of
	// session.Config.Vars see the populated template vars.
	session.Config.Vars = interfaceVars

	skillDirs := teamSkillSearchPaths(absDir)
	if options.SkillSearchPaths != nil {
		skillDirs = options.SkillSearchPaths
	}

	allSkills := skill.DiscoverSkills(skillDirs, false)

	includeSkills := skill.ParseSkillList(session.Config.Skills)
	excludeSkills := skill.ParseSkillList(session.Config.SkillsExclude)
	session.Skills = skill.FilterSkills(allSkills, includeSkills, excludeSkills)

	if len(forcedSkills) > 0 {
		forcedSet := map[string]bool{}
		for _, name := range forcedSkills {
			forcedSet[strings.ToLower(strings.TrimSpace(name))] = true
		}
		// Build set of already-added skill names for O(1) duplicate check
		existingSet := map[string]bool{}
		for _, s := range session.Skills {
			existingSet[strings.ToLower(s.Name)] = true
		}
		// Warn about unmatched forced skill names
		knownSkills := map[string]bool{}
		for _, sk := range allSkills {
			knownSkills[strings.ToLower(sk.Name)] = true
		}
		for _, name := range forcedSkills {
			trimmed := strings.TrimSpace(name)
			if trimmed != "" && !knownSkills[strings.ToLower(trimmed)] {
				hulog.Printf("warning: forced skill %q not found in discovered skills\n", trimmed)
			}
		}
		for _, sk := range allSkills {
			lowerName := strings.ToLower(sk.Name)
			if forcedSet[lowerName] && !existingSet[lowerName] {
				session.Skills = append(session.Skills, sk)
				existingSet[lowerName] = true
			}
		}
	}
	session.Skills = skill.ExpandSkillDependenciesForSet(session.Skills, allSkills, excludeSkills)
	if err := validateDecisionPrimitiveGrants(session); err != nil {
		return nil, err
	}

	return session, nil
}

func teamSkillSearchPaths(teamDir string) []string {
	dirs := []string{filepath.Join(teamDir, "skills")}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		dirs = append(dirs, filepath.Join(cwd, ".agents", "skills"))
	}
	return append(dirs, filepath.Join(os.Getenv("HOME"), ".agents", "skills"))
}

// normalizeMemoryID lowercases and trims the input, then validates it
// contains only safe characters (alphanumeric, hyphen, underscore). It
// rejects path separators and other characters that could break scope
// queries or filesystem paths. Returns the normalized ID or an error.
func normalizeMemoryID(name string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(name))
	if id == "" {
		return "", nil
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return "", fmt.Errorf("memory-id %q contains invalid character %q; only lowercase letters, digits, hyphen, and underscore are allowed", name, string(r))
		}
	}
	return id, nil
}

// resolveWorkerMemoryPolicy merges a raw agent-level policy, a raw team-level
// default, and the built-in default into a single resolved policy. Agent
// fields take precedence over team fields, which take precedence over the
// built-in default.
func resolveWorkerMemoryPolicy(agentRaw, teamRaw rawWorkerMemoryPolicy, builtIn agent.WorkerMemoryPolicy) agent.WorkerMemoryPolicy {
	p := builtIn
	// Apply team defaults first (lower priority).
	if teamRaw.Mode != "" {
		p.Mode = agent.WorkerMemoryMode(teamRaw.Mode)
	}
	if teamRaw.AutoRecall != nil {
		p.AutoRecall = *teamRaw.AutoRecall
	}
	if teamRaw.AutoSave != nil {
		p.AutoSave = *teamRaw.AutoSave
	}
	if teamRaw.MaxItems != nil {
		p.MaxItems = *teamRaw.MaxItems
	}
	if teamRaw.MaxTokens != nil {
		p.MaxTokens = *teamRaw.MaxTokens
	}
	if teamRaw.SessionTTL != "" {
		p.SessionTTL = teamRaw.SessionTTL
	}
	if teamRaw.PersistentTTL != "" {
		p.PersistentTTL = teamRaw.PersistentTTL
	}
	// Apply agent overrides (higher priority).
	if agentRaw.Mode != "" {
		p.Mode = agent.WorkerMemoryMode(agentRaw.Mode)
	}
	if agentRaw.AutoRecall != nil {
		p.AutoRecall = *agentRaw.AutoRecall
	}
	if agentRaw.AutoSave != nil {
		p.AutoSave = *agentRaw.AutoSave
	}
	if agentRaw.MaxItems != nil {
		p.MaxItems = *agentRaw.MaxItems
	}
	if agentRaw.MaxTokens != nil {
		p.MaxTokens = *agentRaw.MaxTokens
	}
	if agentRaw.SessionTTL != "" {
		p.SessionTTL = agentRaw.SessionTTL
	}
	if agentRaw.PersistentTTL != "" {
		p.PersistentTTL = agentRaw.PersistentTTL
	}
	return p
}

// validateWorkerMemoryPolicy checks that the resolved policy has a valid mode,
// non-negative limits, and parseable TTL strings.
func validateWorkerMemoryPolicy(p agent.WorkerMemoryPolicy) error {
	switch p.Mode {
	case agent.WorkerMemoryOff, agent.WorkerMemorySession, agent.WorkerMemoryPersistent:
		// valid
	default:
		return fmt.Errorf("invalid memory mode %q: must be off, session, or persistent", p.Mode)
	}
	if p.MaxItems < 0 {
		return fmt.Errorf("max-items must be non-negative, got %d", p.MaxItems)
	}
	if p.MaxTokens < 0 {
		return fmt.Errorf("max-tokens must be non-negative, got %d", p.MaxTokens)
	}
	if p.SessionTTL != "" && p.SessionTTL != "0" {
		if _, err := time.ParseDuration(p.SessionTTL); err != nil {
			return fmt.Errorf("invalid session-ttl %q: %w", p.SessionTTL, err)
		}
	}
	if p.PersistentTTL != "" && p.PersistentTTL != "0" {
		if _, err := time.ParseDuration(p.PersistentTTL); err != nil {
			return fmt.Errorf("invalid persistent-ttl %q: %w", p.PersistentTTL, err)
		}
	}
	return nil
}

// resolveAndValidateWorkerMemory applies team defaults to agents that didn't
// override their memory policy, normalizes each agent's memory-id (falling
// back to the normalized agent name), and detects duplicate memory-ids
// within the same team.
func resolveAndValidateWorkerMemory(session *TeamSession) error {
	teamDefaults := session.Config.WorkerMemory
	seenIDs := map[string]string{}        // memory-id → agent name (for duplicate detection)
	visited := map[*agent.AgentDef]bool{} // session.Agents registers one *AgentDef under both its file-alias key and its (possibly different) name key; visit each def once.
	for _, def := range session.Agents {
		if visited[def] {
			continue
		}
		visited[def] = true
		// If the agent's policy is still the built-in default (i.e. the agent
		// frontmatter didn't set a memory block), apply team defaults.
		if !agentMemoryOverridden(def.Memory) {
			def.Memory = teamDefaults
		}
		// Normalize memory-id: use explicit memory-id if set, otherwise
		// fall back to the normalized agent name.
		id := def.MemoryID
		if id == "" {
			id = def.Name
		}
		normalized, err := normalizeMemoryID(id)
		if err != nil {
			return fmt.Errorf("agent %s: %w", def.Name, err)
		}
		def.MemoryID = normalized
		// Duplicate detection: only check agents with mode != off, since
		// off-mode agents don't use memory and their memory-id is irrelevant.
		if def.Memory.Mode != agent.WorkerMemoryOff && normalized != "" {
			if existing, dup := seenIDs[normalized]; dup {
				return fmt.Errorf("duplicate memory-id %q: agents %q and %q share the same identity", normalized, existing, def.Name)
			}
			seenIDs[normalized] = def.Name
		}
	}
	return nil
}

// agentMemoryOverridden returns true when the policy differs from the
// built-in default in any field, indicating the agent frontmatter set a
// memory block.
func agentMemoryOverridden(p agent.WorkerMemoryPolicy) bool {
	d := agent.DefaultWorkerMemoryPolicy()
	return p.Mode != d.Mode || p.AutoRecall != d.AutoRecall || p.AutoSave != d.AutoSave ||
		p.MaxItems != d.MaxItems || p.MaxTokens != d.MaxTokens ||
		p.SessionTTL != d.SessionTTL || p.PersistentTTL != d.PersistentTTL
}
