package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/config"
	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/decisionrt/catalog"
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
	"github.com/kjelly/hufu/internal/llmtimeout"
	"github.com/kjelly/hufu/internal/media"
	"github.com/kjelly/hufu/internal/notify"
	"github.com/kjelly/hufu/internal/ollamaquota"
	"github.com/kjelly/hufu/internal/providerintrospection"
	"github.com/kjelly/hufu/internal/providerproxy"
	"github.com/kjelly/hufu/internal/semantic"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

const DefaultMaxSteps = 30
const DefaultCoordinatorMaxSteps = 20

// Default generation settings favor deterministic, reliable agent behavior
// for tool use and code changes while retaining enough sampling diversity.
const (
	DefaultTemperature = "0.2"
	DefaultTopP        = "0.9"
	DefaultMaxTokens   = "16384"
)

type GenerationParams struct {
	Model string
	// ContextWindow is an operator-supplied context capacity override. A
	// positive value is registered as exact capacity during team setup.
	ContextWindow int
	Temperature   string
	MaxTokens     string
	TopP          string
	TopK          string
	// ReasoningEffort controls how much a reasoning-capable model "thinks"
	// before answering: high, medium, low, or none. Passed through to the
	// OpenAI-compatible reasoning_effort request field.
	ReasoningEffort string
}

// ValidReasoningEfforts are the common reasoning_effort values accepted by
// OpenAI-compatible reasoning endpoints.
var ValidReasoningEfforts = map[string]bool{
	"high":   true,
	"medium": true,
	"low":    true,
	"none":   true,
}

// ProviderCapabilities describes which generation-parameter knobs a wire
// protocol actually forwards to the backend. Fantasy silently drops an
// AgentOption/AgentCall field the active provider implementation doesn't
// read — it does not error — so a sampler configured against an
// unsupporting provider looks like it "did nothing" with no indication why.
type ProviderCapabilities struct {
	TopK            bool
	ReasoningEffort bool
}

// OpenAICompatCapabilities describes the parameters Hufu forwards through
// Fantasy's OpenAI-compatible provider. OpenAI-compatible local servers
// commonly accept reasoning_effort, but top_k is not part of the shared
// chat-completions request contract.
var OpenAICompatCapabilities = ProviderCapabilities{TopK: false, ReasoningEffort: true}

var unsupportedSamplerWarnSeen sync.Map

// warnUnsupportedSamplerOnce logs once per (agent, param) pair that a
// configured sampler has no effect against the active provider, instead of
// leaving the mismatch to look like a silent no-op.
func warnUnsupportedSamplerOnce(agentName, param string) {
	key := agentName + ":" + param
	if _, loaded := unsupportedSamplerWarnSeen.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	log.Printf("warning: agent %q configures %s, but Hufu's OpenAI-compatible provider does not forward it to the backend — the setting has no effect", agentName, param)
}

type MCPInputConfig struct {
	Name        string `yaml:"name"`
	Description string `yaml:"desc"`
	Type        string `yaml:"type"` // string, number, boolean
	Required    bool   `yaml:"required"`
}

// UnmarshalYAML allows MCPInputConfig to be defined as a simple string or an object
func (i *MCPInputConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err == nil {
		i.Name = s
		i.Required = true
		i.Type = "string"
		return nil
	}
	type plain MCPInputConfig
	var p plain
	if err := unmarshal(&p); err != nil {
		return err
	}
	*i = MCPInputConfig(p)
	if i.Type == "" {
		i.Type = "string"
	}
	return nil
}

type MCPToolConfig struct {
	Cmd    string           `yaml:"cmd"`
	Desc   string           `yaml:"desc"`
	Inputs []MCPInputConfig `yaml:"inputs"`
	Shell  string           `yaml:"shell"`
	Dir    string           `yaml:"dir"`
}

type AgentDef struct {
	Name           string
	FileAlias      string
	Description    string
	Tools          string
	Role           string
	System         string
	Capabilities   string
	Skills         string
	Guard          []string
	Timeout        int64
	MaxRetries     int
	MaxSteps       int
	AllowedPaths   []string
	RestrictedPath string
	NoNet          bool
	ForceMCP       bool
	RestrictedSSH  *sshpolicy.RolePolicy `yaml:"restricted-ssh,omitempty" json:"restricted_ssh,omitempty"`
	Shell          string
	MCPTools       map[string]MCPToolConfig
	// Requirements declares machine-readable prerequisites that must remain
	// satisfiable after team, profile, and CLI policy are merged. It avoids
	// inferring mandatory capabilities from free-form agent prose.
	Requirements ContractRequirements
	ProviderURL  string
	// SideEffect is the default side-effect classification for tasks delegated
	// to this agent (none/browser_interaction/workspace_write/external_write/infra_mutation/
	// credential_mutation). Empty = infer from Tools at task creation time.
	SideEffect string
	// Recovery is the default interrupted-task recovery policy for this agent
	// (retry/reconcile/manual/never). Empty = derive from SideEffect at resume.
	Recovery string
	// ReconcileTool is an optional read-only probe command used during crash
	// recovery to classify whether an interrupted task completed.
	ReconcileTool string
	// ToolRecovery declares, per tool this agent may invoke, whether that
	// tool's operation can be undone or reconciled. The commit gate reads it
	// for the exact tool a worker is about to run; see tool_recovery.go.
	ToolRecovery map[string]ToolRecoveryDecl
	// MemoryID is the stable worker identity for per-worker memory. When
	// empty, the runtime falls back to the normalized agent Name. Renaming
	// an agent while preserving MemoryID keeps its memory continuity.
	MemoryID string
	// Memory is the per-worker memory policy resolved from agent frontmatter,
	// team defaults, and built-in defaults (in that precedence order).
	Memory      WorkerMemoryPolicy
	Generation  GenerationParams
	ExtraModels []string
	// ReasoningEffortByModel overrides Generation.ReasoningEffort for a qualified target.
	ReasoningEffortByModel map[string]string `json:",omitempty"`
	// SubagentProvider is this agent's default SubagentProvider (e.g.
	// "codex"). Empty defers to the team default, then "hufu-local"
	// (docs/architecture/execution-runtime.md).
	SubagentProvider string
	// ResultContract is the default result contract for tasks delegated to
	// this agent. A static contract task may override it; a coordinator
	// payload never can.
	ResultContract *ResultContractSpec
	// ResultTransport is static execution policy; dynamic task JSON cannot set it.
	ResultTransport ResultTransport `json:"result_transport,omitempty" yaml:"result-transport,omitempty"`
	// WorkerWorkspace overrides the team's worker-workspace default for this
	// agent.
	WorkerWorkspace *WorkerWorkspaceSpec
	// ExecutionRoute names the hufu.yaml execution route that supplies this
	// worker's ordered targets. It cannot be combined with Generation.Model.
	ExecutionRoute string
}

// ContractRequirements describes prerequisites for a team or worker without
// coupling hufu to a particular task domain or external program.
type ContractRequirements struct {
	Tools       []string          `yaml:"tools" json:"tools,omitempty"`
	Model       ModelRequirements `yaml:"model" json:"model,omitempty"`
	Environment []string          `yaml:"environment" json:"environment,omitempty"`
	Paths       []string          `yaml:"paths" json:"paths,omitempty"`
	Interactive bool              `yaml:"interactive" json:"interactive,omitempty"`
	Network     bool              `yaml:"network" json:"network,omitempty"`
	PlanFirst   bool              `yaml:"plan-first" json:"plan_first,omitempty"`
}

// ModelRequirements declares capabilities that the selected model must
// provide. False values are the zero value: requirements are additive and
// only an explicit true asks the runtime to enforce a capability.
type ModelRequirements struct {
	Tools       bool `yaml:"tools" json:"tools,omitempty"`
	Attachments bool `yaml:"attachments" json:"attachments,omitempty"`
	Reasoning   bool `yaml:"reasoning" json:"reasoning,omitempty"`
	Temperature bool `yaml:"temperature" json:"temperature,omitempty"`
	MinContext  int  `yaml:"min-context" json:"min_context,omitempty"`
}

// WorkerMemoryMode controls whether a worker has private memory and how long
// it persists. The default is off — all memory remains shared.
type WorkerMemoryMode string

const (
	WorkerMemoryOff        WorkerMemoryMode = "off"
	WorkerMemorySession    WorkerMemoryMode = "session"
	WorkerMemoryPersistent WorkerMemoryMode = "persistent"
)

// WorkerMemoryPolicy is the resolved per-worker memory configuration. TTL
// fields are string durations (e.g. "168h", "0") parsed at load time; an
// empty string uses the built-in default, "0" means no expiry.
type WorkerMemoryPolicy struct {
	Mode          WorkerMemoryMode `yaml:"mode" json:"mode"`
	AutoRecall    bool             `yaml:"auto-recall" json:"auto_recall"`
	AutoSave      bool             `yaml:"auto-save" json:"auto_save"`
	MaxItems      int              `yaml:"max-items" json:"max_items"`
	MaxTokens     int              `yaml:"max-tokens" json:"max_tokens"`
	SessionTTL    string           `yaml:"session-ttl" json:"session_ttl"`
	PersistentTTL string           `yaml:"persistent-ttl" json:"persistent_ttl"`
}

// DefaultWorkerMemoryPolicy returns the built-in defaults: mode=off,
// auto-recall=true, auto-save=true, max-items=5, max-tokens=1500,
// session-ttl=168h, persistent-ttl=0 (no expiry).
func DefaultWorkerMemoryPolicy() WorkerMemoryPolicy {
	return WorkerMemoryPolicy{
		Mode:          WorkerMemoryOff,
		AutoRecall:    true,
		AutoSave:      true,
		MaxItems:      5,
		MaxTokens:     1500,
		SessionTTL:    "168h",
		PersistentTTL: "0",
	}
}

type MemoryLearningMode string

const (
	MemoryLearningOff     MemoryLearningMode = "off"
	MemoryLearningObserve MemoryLearningMode = "observe"
	MemoryLearningShadow  MemoryLearningMode = "shadow"
	MemoryLearningActive  MemoryLearningMode = "active"
)

// MemoryLearningPolicy controls outcome-driven memory observation and
// ranking. Off is deliberately the default and preserves existing prompts.
type MemoryLearningPolicy struct {
	Mode                MemoryLearningMode `yaml:"mode" json:"mode"`
	PolicyVersion       string             `yaml:"policy-version" json:"policy_version"`
	PriorAlpha          float64            `yaml:"prior-alpha" json:"prior_alpha"`
	PriorBeta           float64            `yaml:"prior-beta" json:"prior_beta"`
	UtilityPercentile   float64            `yaml:"utility-percentile" json:"utility_percentile"`
	MaxCreditPerSignal  float64            `yaml:"max-credit-per-signal" json:"max_credit_per_signal"`
	MinConfirmedSupport int                `yaml:"min-confirmed-support" json:"min_confirmed_support"`
	MinIndependentTasks int                `yaml:"min-independent-tasks" json:"min_independent_tasks"`
	MaxHarmRate         float64            `yaml:"max-harm-rate" json:"max_harm_rate"`
	// StaleAfter marks fully verified knowledge stale when its most recent
	// strong evidence (objective verification, run acceptance, or a causally
	// attributed failure) is older than this duration. Retrieval and use
	// reports do not count. Zero disables stale classification.
	StaleAfter time.Duration `yaml:"stale-after" json:"stale_after"`
}

func DefaultMemoryLearningPolicy() MemoryLearningPolicy {
	return MemoryLearningPolicy{
		Mode: MemoryLearningOff, PolicyVersion: "memory-policy-v1",
		PriorAlpha: 1, PriorBeta: 1, UtilityPercentile: 0.10,
		MaxCreditPerSignal: 1, MinConfirmedSupport: 2,
		MinIndependentTasks: 2, MaxHarmRate: 0,
		StaleAfter: 30 * 24 * time.Hour,
	}
}

type TeamConfig struct {
	CollectorResponseChannel CollectorResponseChannel `yaml:"collector-response-channel,omitempty" json:"collector_response_channel,omitempty"`
	Media                    *media.Policy            `yaml:"media" json:"media,omitempty"`
	// RequestAcceptance freezes explicit invocation requirements and checks them at finish.
	RequestAcceptance bool `yaml:"request-acceptance" json:"request_acceptance,omitzero"`
	Name              string
	Description       string
	// MaxRounds bounds normal coordinator progress; it is not a task retry
	// budget. Teams with a declared checkpoint workflow can set
	// MinimumCoordinatorRounds so validation rejects an undersized limit.
	MaxRounds                int
	MinimumCoordinatorRounds int
	MaxSteps                 int
	WorkspaceDir             string
	Timeout                  int64
	VerifyTimeout            int64
	MaxRetries               int
	// AutoReport writes the execution report after every run for this team,
	// even when the caller did not pass the global --report flag.
	AutoReport      bool
	ExecutionReport ExecutionReportConfig `yaml:"execution-report,omitempty" json:"execution_report,omitzero"`
	// AllowFreeTextResults permits a narrowly scoped compatibility path for
	// explicitly read-only workers that return a final textual report but do
	// not support the submit_result tool protocol. It never applies to a task
	// that can change state.
	AllowFreeTextResults      bool
	ResultRepairFallbackModel string
	Generation                GenerationParams
	// WorkerModel and CoordinatorModel are canonical execution selectors. The
	// legacy Generation.Model remains readable during migration.
	WorkerModel       string `yaml:"worker-model" json:"worker_model,omitempty"`
	CoordinatorModel  string `yaml:"coordinator-model" json:"coordinator_model,omitempty"`
	DefaultLLMBackend string `yaml:"default-llm-backend" json:"default_llm_backend,omitempty"`
	Skills            string
	SkillsExclude     string
	ProviderURL       string
	ProviderAPIKey    string
	Providers         map[string]config.ProviderConfig
	Backends          map[string]config.BackendConfig `yaml:"backends" json:"backends,omitempty"`
	ModelList         []config.ModelEntry
	SidecarModel      string
	GuardModel        string
	OperationPolicy   string `yaml:"operation-policy,omitempty" json:"operation_policy,omitempty"`
	JudgeModel        string
	PlanReviewerModel string
	MaxConcurrent     int
	StallThreshold    string
	// MaxCoordinatorTurns bounds automatic continuation turns after a
	// coordinator step limit. Zero uses the built-in safe default.
	MaxCoordinatorTurns int
	// EscalateOnRetry makes every task retry escalate to the next stronger
	// model in ModelList (ordered weakest→strongest) by default.
	EscalateOnRetry bool
	Notify          notify.NotifyConfig
	AllowedPaths    []string
	RestrictedPath  string
	NoNet           bool
	ForceMCP        bool
	RestrictedSSH   *sshpolicy.TeamPolicy `yaml:"restricted-ssh,omitempty" json:"restricted_ssh,omitempty"`
	ProjectContext  bool
	Shell           string
	Vars            map[string]interface{}
	// DeprecatedVars maps retired template variables to team-owned migration guidance.
	DeprecatedVars map[string]string
	// WorkerContextSize bounds the injected project context (AGENTS.md) in
	// tokens, not characters — see coordinator's getWorkerContextSize.
	WorkerContextSize int
	ToolsAllowed      []string // List of explicitly allowed tools
	ToolsDenied       []string // List of tools never exposed to workers in this team
	Requirements      ContractRequirements
	Delegation        DelegationPolicy
	Preflight         []CapabilityRequirement
	// RequiredResources are hash-locked skill/prompt/project_rules/schema
	// declarations resolved before the first provider/model call (spec.md
	// "Generic Required Resource Lock"). An empty list is a no-op — legacy
	// teams that never declare any keep today's behavior unchanged.
	RequiredResources []RequiredResourceSpec `yaml:"required-resources" json:"required_resources,omitempty"`
	// Workflow, Policies, and Verification describe an optional runtime-owned
	// phase contract. When configured, Hufu—not coordinator prose—controls the
	// PREPARE → AUDIT → EXECUTE → VERIFY progression.
	Workflow     WorkflowConfig
	Policies     WorkflowPolicies
	Capabilities CapabilityConfig
	Verification VerificationConfig
	Retry        RetryConfig
	// ActionProviders bind generic capability names to team-configured command,
	// trusted-static Go, or MCP tool adapters. The core never interprets an
	// adapter's domain-specific schema.
	ActionProviders map[string]ActionProviderConfig

	// Unattended runs the team without any blocking human interaction:
	// ask_user returns a safe default instead of reading stdin, --steps/--tui
	// are disabled, and only explicitly-allowed tools may run (deny-by-default).
	Unattended bool
	// AutoApprove lets ask_user auto-select clearly safe options when one is
	// available. Dangerous or ambiguous choices still prompt the user.
	AutoApprove bool
	// MaxWallClock caps total run wall-clock time in seconds (0 = unlimited).
	// When exceeded, the coordinator force-enters wrap-up and refuses new tasks.
	MaxWallClock int64
	// MaxTotalTokens caps cumulative LLM token usage across the run (0 = unlimited).
	MaxTotalTokens int64
	// CostPolicy is the normalized generation-only economic policy. The global
	// price catalog is host-owned and bound separately on TeamSession.
	CostPolicy cost.RunPolicy
	// Acceptance is an optional shell command run when the coordinator finishes;
	// a non-zero exit marks the run as not-accepted.
	Acceptance     string
	AcceptanceSpec *AcceptanceSpec
	// AcceptanceMode controls whether a failed acceptance command is advisory
	// or blocks the run. It is kept separate from AcceptanceSpec.Mode for
	// compatibility with the historical goal-mode field.
	AcceptanceMode string
	// Rollback is an optional shell command run on acceptance failure in unattended mode.
	Rollback string
	// ExecutionProfile specifies named defaults like strict-verification.
	ExecutionProfile string
	// GoalMode specifies outcome vs exploratory mode.
	GoalMode    string
	Reliability ReliabilityConfig
	// WorkerMemory is the team-level default worker memory policy. Individual
	// agents can override it via their frontmatter `memory:` block.
	WorkerMemory WorkerMemoryPolicy
	// WorkerWorkspace is the team-level default worker-workspace; an agent's
	// own setting overrides it. Nil means shared.
	WorkerWorkspace *WorkerWorkspaceSpec
	// ExecutionRoute is the team-level default execution route for workers
	// that set neither their own route nor their own model.
	ExecutionRoute  string
	ResultTransport ResultTransport `json:"result_transport,omitempty" yaml:"result-transport,omitempty"`
	MemoryLearning  MemoryLearningPolicy
	ContextRouting  ContextRoutingPolicy
	// Compaction controls coordinator history retention and deterministic
	// normalization of verified tool evidence. It is team-scoped; agent
	// frontmatter cannot override these safety limits.
	Compaction CompactionPolicy
	// ContextArtifacts controls opt-in offload of large tool results to the
	// artifact store. The zero value is disabled.
	ContextArtifacts ContextArtifactsPolicy
	// Decision configures the decision-aware runtime's rigor profiles. An
	// absent block resolves every task to the reserved "off" profile, which
	// preserves pre-decision behavior exactly
	// (docs/architecture/decision-runtime.md §8, §10).
	Decision DecisionConfig
	// DecisionPrimitives are explicitly granted, bounded helper decisions;
	// they do not replace the higher-level DecisionEngine.
	DecisionRuntime    settings.Config
	DecisionPrimitives map[string]catalog.Entry
	// ControlDecisions is the team's control-decisions block for hufu's own
	// runtime decision points (docs/architecture/decision-primitive.md §59).
	// The host merges hufu.yaml's block under it before the coordinator is
	// built; the team's fields win.
	ControlDecisions control.Config
	// SemanticRetrieval is the team's semantic-retrieval block. hufu.yaml's
	// block is merged under it; the team's fields win.
	SemanticRetrieval semantic.Config
	Belief            *BeliefConfig
	DiagnosticLoop    *DiagnosticLoopConfig
	// RequestContract is the single normalized team-level request contract
	// owner. It is authoring-independent so decision profile selection cannot
	// accidentally carry a second request contract authority.
	RequestContract RequestContractConfig
	// CapabilityRegistry holds maintainer-authored capability claims per
	// configured agent name, keyed by agent name (plan.md Stage 8; spec1.md
	// §12). These are distinct from — and trusted above — an agent's
	// self-declared capabilities extracted from its own system prompt: a
	// human wrote these into team.yaml, the agent did not write them about
	// itself.
	CapabilityRegistry map[string][]DeclaredCapability
	// RoutingPolicy is team-wide capability-routing configuration beyond the
	// per-role required/preferred capability lists (spec.md v2 §12). A team
	// that declares none of it gets today's hardcoded scoring formula
	// exactly, via ScoringWeights' Effective* accessors.
	RoutingPolicy RoutingPolicyConfig
	// SubagentProviderDefault names the team-wide default SubagentProvider
	// for tasks/agents that do not pin one explicitly. Empty resolves to
	// "hufu-local" (docs/architecture/execution-runtime.md).
	SubagentProviderDefault string
	// SubagentProviders declares external SubagentProvider configurations by
	// name. The reserved name "hufu-local" cannot be overridden here.
	SubagentProviders map[string]SubagentProviderConfig
}

// RoutingPolicyConfig is the yaml `routing-policy` block (spec.md v2 §12).
type RoutingPolicyConfig struct {
	Scoring RoutingScoringConfig `yaml:"scoring,omitempty"`
}

// RoutingScoringConfig is the yaml `routing-policy.scoring` block.
type RoutingScoringConfig struct {
	Weights ScoringWeights `yaml:"weights,omitempty"`
}

// ScoringWeights configures CapabilityRegistry's deterministic weighted
// ranking formula (spec.md v2 §12). Every weight defaults to today's
// hardcoded behavior when left unset (the zero value): required-match
// contributes its full confidence, preferred-match contributes half, and
// cost contributes nothing. A team can only ever *narrow or reorder* an
// already-authorized candidate set this way — weights never grant a
// candidate that failed the required-capability check.
type ScoringWeights struct {
	RequiredMatch  float64 `yaml:"required-match,omitempty"`
	PreferredMatch float64 `yaml:"preferred-match,omitempty"`
	// Cost only ever affects ranking when explicitly set to a non-zero
	// value; unlike RequiredMatch/PreferredMatch, zero has no separate
	// "default" to fall back to, because "cost does not affect ranking" is
	// itself the correct default.
	Cost float64 `yaml:"cost,omitempty"`
}

// defaultRequiredMatchWeight/defaultPreferredMatchWeight reproduce the
// scoring formula CapabilityRegistry used before ScoringWeights existed.
const (
	defaultRequiredMatchWeight  = 1.0
	defaultPreferredMatchWeight = 0.5
)

// EffectiveRequiredMatch defaults to defaultRequiredMatchWeight.
func (w ScoringWeights) EffectiveRequiredMatch() float64 {
	if w.RequiredMatch == 0 {
		return defaultRequiredMatchWeight
	}
	return w.RequiredMatch
}

// EffectivePreferredMatch defaults to defaultPreferredMatchWeight.
func (w ScoringWeights) EffectivePreferredMatch() float64 {
	if w.PreferredMatch == 0 {
		return defaultPreferredMatchWeight
	}
	return w.PreferredMatch
}

// EffectiveCost has no default beyond zero: an unset Cost correctly means
// "cost does not affect ranking", not "use some non-zero default weight".
func (w ScoringWeights) EffectiveCost() float64 { return w.Cost }

// Validate rejects a negative weight, which would let cost or a capability
// match *penalize* a candidate rather than merely fail to reward it — a
// surprising inversion no config should produce by accident.
func (w ScoringWeights) Validate() error {
	if w.RequiredMatch < 0 || w.PreferredMatch < 0 || w.Cost < 0 {
		return fmt.Errorf("routing-policy.scoring.weights must not be negative")
	}
	return nil
}

// CompactionPolicy is the team-level safety policy for coordinator history and
// large tool output. Zero values are never treated as disabled limits; callers
// must resolve them through DefaultCompactionPolicy.
type CompactionPolicy struct {
	MaxHistoryMessages          int `json:"max_history_messages" yaml:"max-history-messages"`
	RetainHistoryMessages       int `json:"retain_history_messages" yaml:"retain-history-messages"`
	VerifiedHistoryTargetTokens int `json:"verified_history_target_tokens" yaml:"verified-history-target-tokens"`
	ToolOutputMaxBytes          int `json:"tool_output_max_bytes" yaml:"tool-output-max-bytes"`
	ToolOutputMaxRunes          int `json:"tool_output_max_runes" yaml:"tool-output-max-runes"`
	ToolOutputMaxTokens         int `json:"tool_output_max_tokens" yaml:"tool-output-max-tokens"`
	DiagnosticMaxLines          int `json:"diagnostic_max_lines" yaml:"diagnostic-max-lines"`
	DiagnosticMaxTokens         int `json:"diagnostic_max_tokens" yaml:"diagnostic-max-tokens"`
}

// DefaultCompactionPolicy preserves the pre-P3 coordinator behavior while
// making every large-output bound explicit.
func DefaultCompactionPolicy() CompactionPolicy {
	return CompactionPolicy{
		MaxHistoryMessages:          100,
		RetainHistoryMessages:       80,
		VerifiedHistoryTargetTokens: 16_000,
		ToolOutputMaxBytes:          24_576,
		ToolOutputMaxRunes:          6_000,
		ToolOutputMaxTokens:         1_500,
		DiagnosticMaxLines:          32,
		DiagnosticMaxTokens:         768,
	}
}

// Validate rejects unsafe or ambiguous policy values. In particular, zero is
// not an opt-out because these limits protect provider and persistence paths.
func (p CompactionPolicy) Validate() error {
	if p.MaxHistoryMessages <= 0 || p.RetainHistoryMessages <= 0 || p.RetainHistoryMessages >= p.MaxHistoryMessages {
		return fmt.Errorf("compaction history limits must be positive and retain-history-messages < max-history-messages")
	}
	if p.VerifiedHistoryTargetTokens <= 0 {
		return fmt.Errorf("compaction output limits must be positive")
	}
	minimum := contextstore.ToolResultMandatoryMinimum()
	if p.ToolOutputMaxBytes < minimum.Bytes || p.ToolOutputMaxRunes < minimum.Runes || p.ToolOutputMaxTokens < minimum.Tokens {
		return fmt.Errorf("tool output caps must allow mandatory provenance envelope (minimum bytes=%d runes=%d tokens=%d)", minimum.Bytes, minimum.Runes, minimum.Tokens)
	}
	if p.DiagnosticMaxLines <= 0 || p.DiagnosticMaxTokens <= 0 {
		return fmt.Errorf("compaction diagnostic limits must be positive")
	}
	if p.DiagnosticMaxTokens > p.ToolOutputMaxTokens {
		return fmt.Errorf("diagnostic-max-tokens must be <= tool-output-max-tokens")
	}
	if p.DiagnosticMaxLines > p.ToolOutputMaxRunes {
		return fmt.Errorf("diagnostic-max-lines must be <= tool-output-max-runes")
	}
	return nil
}

// WorkflowConfig is provider-neutral phase ordering for a team execution.
// Empty Phases preserves legacy prompt-driven orchestration.
type WorkflowConfig struct {
	Phases []string `json:"phases,omitempty" yaml:"phases,omitempty"`
}

// WorkflowPolicies control the generic runtime state machine. A configured
// workflow defaults to requiring each phase to succeed and forbidding skips.
type WorkflowPolicies struct {
	RequirePhaseSuccess bool `json:"require_phase_success,omitempty" yaml:"require_phase_success,omitempty"`
	AllowPhaseSkip      bool `json:"allow_phase_skip,omitempty" yaml:"allow_phase_skip,omitempty"`
	MaxRetries          int  `json:"max_retries,omitempty" yaml:"max_retries,omitempty"`
	FailFast            bool `json:"fail_fast,omitempty" yaml:"fail_fast,omitempty"`
}

// VerificationConfig controls the generic whole-workflow finish gate.
type VerificationConfig struct {
	Required bool `json:"required,omitempty" yaml:"required,omitempty"`
}

// RetryConfig is runtime-owned retry policy for configured workflows. A zero
// limit defers to the task's existing max-retries value for compatibility.
type RetryConfig struct {
	Transient RetryTransientConfig `json:"transient,omitempty" yaml:"transient,omitempty"`
	Repair    RetryRepairConfig    `json:"repair,omitempty" yaml:"repair,omitempty"`
}

type RetryTransientConfig struct {
	MaxAttempts int `json:"max_attempts,omitempty" yaml:"max_attempts,omitempty"`
}

type RetryRepairConfig struct {
	MaxAttemptsPerFailureSignature int `json:"max_attempts_per_failure_signature,omitempty" yaml:"max_attempts_per_failure_signature,omitempty"`
}

// ActionProviderConfig configures a generic action adapter. Legacy command
// providers use argv without shell interpolation. A golang provider executes
// a team-owned source package through Hufu's embedded trusted-static runtime.
// An mcp provider calls Tool on the team's declared MCP server Server.
// Timeout is expressed in seconds; zero uses the caller context unchanged,
// except that an mcp call without a caller deadline keeps the MCP default.
type ActionProviderConfig struct {
	Runtime string   `json:"runtime,omitempty" yaml:"runtime,omitempty"`
	Source  string   `json:"source,omitempty" yaml:"source,omitempty"`
	Mode    string   `json:"mode,omitempty" yaml:"mode,omitempty"`
	Command []string `json:"command,omitempty" yaml:"command,omitempty"`
	Dir     string   `json:"dir,omitempty" yaml:"dir,omitempty"`
	Server  string   `json:"server,omitempty" yaml:"server,omitempty"`
	Tool    string   `json:"tool,omitempty" yaml:"tool,omitempty"`
	Timeout int64    `json:"timeout,omitempty" yaml:"timeout,omitempty"`
}

// SubagentProviderConfig configures one external SubagentProvider driver
// (docs/architecture/execution-runtime.md). Structural
// validation only happens at parse time; constructing/registering the
// actual provider (and any process/model call) is a later runtime phase.
type SubagentProviderConfig struct {
	Type               string   `json:"type" yaml:"type"`
	Command            []string `json:"command" yaml:"command"`
	Protocol           string   `json:"protocol,omitempty" yaml:"protocol,omitempty"`
	StartupTimeout     string   `json:"startup_timeout,omitempty" yaml:"startup-timeout,omitempty"`
	InterruptGrace     string   `json:"interrupt_grace,omitempty" yaml:"interrupt-grace,omitempty"`
	ShutdownGrace      string   `json:"shutdown_grace,omitempty" yaml:"shutdown-grace,omitempty"`
	MaxEventBytes      int64    `json:"max_event_bytes,omitempty" yaml:"max-event-bytes,omitempty"`
	MaxTranscriptBytes int64    `json:"max_transcript_bytes,omitempty" yaml:"max-transcript-bytes,omitempty"`
	ExecutionWorld     string   `json:"execution_world,omitempty" yaml:"execution-world,omitempty"`
	InheritEnv         []string `json:"inherit_env,omitempty" yaml:"inherit-env,omitempty"`
	// MaxConcurrent independently limits attempts dispatched through this
	// canonical agent backend. Zero leaves only the team-wide limit in force.
	MaxConcurrent int `json:"max_concurrent,omitempty" yaml:"max-concurrent,omitempty"`
}

// CapabilityConfig names provider-neutral capabilities required by a runtime
// workflow. Enforcement is delegated to the runtime/provider capability
// registry; this contract never names a product-specific integration.
type CapabilityConfig struct {
	Required []string `json:"required,omitempty" yaml:"required,omitempty"`
}

// DeclaredCapability is one maintainer-authored capability claim about a
// configured worker (plan.md Stage 8; spec1.md §12.1). DeclaredAt and
// StaleAfter are strings, not time.Time/time.Duration, so the YAML decoder
// never has to parse either directly — the same pattern StopPolicy.MaxDuration
// already uses. A declaration with no DeclaredAt is never treated as stale.
type DeclaredCapability struct {
	Capability string  `yaml:"capability" json:"capability"`
	Confidence float64 `yaml:"confidence,omitempty" json:"confidence,omitempty"`
	CostClass  string  `yaml:"cost-class,omitempty" json:"cost_class,omitempty"`
	DeclaredAt string  `yaml:"declared-at,omitempty" json:"declared_at,omitempty"`
	StaleAfter string  `yaml:"stale-after,omitempty" json:"stale_after,omitempty"`
}

// Validate checks one declaration at team-load time so a malformed
// declared-at/stale-after fails closed before any routing decision ever
// consults it.
func (d DeclaredCapability) Validate() error {
	if strings.TrimSpace(d.Capability) == "" {
		return fmt.Errorf("capability must not be empty")
	}
	if d.Confidence < 0 || d.Confidence > 1 {
		return fmt.Errorf("confidence must be between 0 and 1, got %v", d.Confidence)
	}
	if strings.TrimSpace(d.StaleAfter) != "" {
		if _, err := time.ParseDuration(strings.TrimSpace(d.StaleAfter)); err != nil {
			return fmt.Errorf("stale-after: %w", err)
		}
		if strings.TrimSpace(d.DeclaredAt) == "" {
			return fmt.Errorf("stale-after requires declared-at")
		}
	}
	if strings.TrimSpace(d.DeclaredAt) != "" {
		if _, err := time.Parse(time.RFC3339, strings.TrimSpace(d.DeclaredAt)); err != nil {
			return fmt.Errorf("declared-at: %w", err)
		}
	}
	return nil
}

// DelegationPolicy makes a team's coordinator dispatch contract executable.
// It is deliberately expressed in terms of configured worker names rather
// than provider, project, or task-domain concepts.
type DelegationPolicy struct {
	// PlanDispatch binds worker dispatch to a validated parser result.
	PlanDispatch *PlanDispatchPolicy `json:",omitempty"`
	// AllowedWorkers limits which configured workers the coordinator may
	// dispatch. An empty list preserves the legacy behavior of allowing every
	// configured worker; a non-empty list is both a schema and runtime boundary.
	AllowedWorkers []string
	// InitialBatch is the ordered worker set required for the first delegation.
	// It is enforced only when RequireExactInitialBatch is true.
	InitialBatch []string
	// RequireExactInitialBatch rejects a first delegation whose cardinality or
	// worker order differs from InitialBatch.
	RequireExactInitialBatch bool
	// InitialCoordinatorTool, when non-empty, requires the coordinator's first
	// tool call to use this generic tool name. It prevents exploratory
	// coordinator actions from preceding a configured initial batch.
	InitialCoordinatorTool string
	// BindInitialTaskContracts replaces the execution and output contracts of
	// the configured first batch with same-named static team task contracts.
	// It lets a team freeze safety-critical initial checkpoints without making
	// the coordinator reproduce a long provider JSON object.
	BindInitialTaskContracts bool
	// BindTaskGoalContracts replaces the execution and output contracts of a
	// task that names a static team task contract by ID. It is for later closed
	// checkpoints whose task goal can be dynamic while their execution shape
	// remains coordinator-independent.
	BindTaskGoalContracts bool
	// NoRedispatchAfterSuccess lists workers that may not be delegated again
	// after one of their tasks reached a successful terminal result.
	NoRedispatchAfterSuccess []string
	// ForbidContextFiles removes file-based coordinator-to-worker handoffs for
	// this team. Typed task results remain available, but a coordinator cannot
	// attach workspace/shared files to a delegated task. Teams that do not set
	// this keep the legacy context_files behavior.
	ForbidContextFiles bool
	// TaskGoalInvariants are optional, team-declared boundaries selected by an
	// exact task contract ID and checked before a delegated task creates a TODO
	// or starts a worker.
	TaskGoalInvariants []TaskGoalInvariant
	// CapabilityRouting requires a delegated task's chosen worker to show a
	// declared capability before a TODO is created. Rules are selected by exact
	// task contract ID and can only narrow the already-authorized workers.
	CapabilityRouting []CapabilityRoutingRule
	// RequireTaskContract lists workers whose delegated tasks must carry
	// constraints and an objective verify check. A worker sees only the task
	// the coordinator writes, so a one-line goal drops the user's explicit
	// requirements, and a task without verify earns no verified outcome.
	RequireTaskContract []string
	// ShareRequestWith lists workers that also receive the run's original
	// request as reference context, so they can check the task they were given
	// against what was actually asked.
	ShareRequestWith []string
}

type PlanDispatchPolicy struct {
	Parser   string `yaml:"parser"`
	Executor string `yaml:"executor"`
	Verifier string `yaml:"verifier"`
}

// CapabilityRoutingRule is one maintainer-authored routing requirement.
// ContractID selects the immutable task contract to which it applies;
// RequiredCapability is checked against the CapabilityRegistry.
type CapabilityRoutingRule struct {
	ContractID         string `yaml:"contract-id" json:"contract_id"`
	RequiredCapability string `yaml:"required-capability" json:"required_capability"`
}

// TaskGoalInvariant constrains a task selected by an immutable contract ID.
type TaskGoalInvariant struct {
	ContractID               string             `yaml:"contract-id" json:"contract_id"`
	RequiredLiterals         []string           `yaml:"required-literals" json:"required_literals"`
	ForbiddenLiterals        []string           `yaml:"forbidden-literals" json:"forbidden_literals"`
	RequiredToolSequence     []string           `yaml:"required-tool-sequence" json:"required_tool_sequence"`
	ForbiddenExecutionFields []string           `yaml:"forbidden-execution-fields" json:"forbidden_execution_fields"`
	RequiredTaskReference    *TaskGoalReference `yaml:"required-task-reference" json:"required_task_reference,omitempty"`
	// RequiredTaskReferences is the plural form for a sealed producer set. Each
	// reference must resolve to a distinct completed Todo before a consumer is
	// created. It is intentionally independent from result content: teams own
	// the typed agreement rules, while Hufu owns producer identity and state.
	RequiredTaskReferences []TaskGoalReference `yaml:"required-task-references" json:"required_task_references,omitempty"`
}

// TaskGoalReference makes one line-oriented goal field a runtime-validated
// reference to an already completed TODO. This keeps task identity separate
// from artifact identity and avoids trusting a coordinator's prose claim about
// where an opaque ID came from.
type TaskGoalReference struct {
	GoalPrefix   string `yaml:"goal-prefix" json:"goal_prefix"`
	Agent        string `yaml:"agent" json:"agent"`
	TaskContains string `yaml:"task-contains" json:"task_contains"`
}

// ReliabilityConfig bounds diagnostic and repair work that repeats without
// improving a mandatory outcome criterion.
type ReliabilityConfig struct {
	// Rollout selects the HF-AR-006 reliability-evaluation rollout stage:
	// shadow, warn-only, strict-opt-in, or strict-default. Empty preserves
	// the staged default resolved from whether an acceptance contract exists.
	Rollout                           string `yaml:"rollout" json:"rollout,omitempty"`
	MaxDiagnosticTasksWithoutProgress int    `yaml:"max-diagnostic-tasks-without-progress" json:"max_diagnostic_tasks_without_progress,omitempty"`
	MaxSameFailureFingerprint         int    `yaml:"max-same-failure-fingerprint" json:"max_same_failure_fingerprint,omitempty"`
	MaxRepairsPerCriterion            int    `yaml:"max-repairs-per-criterion" json:"max_repairs_per_criterion,omitempty"`
	// MaxSystemicFailureTasks is the threshold of distinct tasks that have
	// observed an equivalent (component, operation, class, digest) failure
	// before the anti-thrashing circuit breaker escalates to a systemic
	// defect. Defaults to 3 (§6.2). An explicit YAML 0 disables the
	// feature; MaxSystemicFailureTasksSet records whether the value was
	// explicitly set (so reliabilityConfig() can honor a zero override
	// rather than restoring the default). Refs:
	// docs/archive/implementation-plans/generic-task-reliability.md §6.2, WP-10
	MaxSystemicFailureTasks    int  `yaml:"max-systemic-failure-tasks" json:"max_systemic_failure_tasks,omitempty"`
	MaxSystemicFailureTasksSet bool `yaml:"-" json:"-"`
	HardEnforcement            bool `yaml:"hard-enforcement" json:"hard_enforcement,omitempty"`
	WarnOnly                   bool `yaml:"warn-only" json:"warn_only,omitempty"`
	// VerifierLintMode controls the pre-dispatch verifier assertiveness
	// lint (§4.3). "error" (default) rejects non-asserting verifiers before
	// dispatch; "warn" emits a warning event but still dispatches; "off"
	// disables the lint entirely. Refs: docs/archive/implementation-plans/generic-task-reliability.md §4.3, WP-02
	VerifierLintMode string `yaml:"verifier-lint" json:"verifier_lint,omitempty"`
	// MaxTokensWithoutProgress is the no-progress budget on cumulative LLM
	// tokens consumed since the last objective criterion advancement (§8.1).
	// An explicit YAML 0 disables this one counter; unset restores the
	// default. MaxTokensWithoutProgressSet records whether the value was
	// explicitly set so reliabilityConfig() honors a zero override rather
	// than restoring the default. Refs:
	// docs/archive/implementation-plans/generic-task-reliability.md §8.1, WP-12
	MaxTokensWithoutProgress    int  `yaml:"max-tokens-without-progress" json:"max_tokens_without_progress,omitempty"`
	MaxTokensWithoutProgressSet bool `yaml:"-" json:"-"`
	// MaxTokensPerAttempt bounds a single worker attempt before it can consume
	// the entire run budget. Zero disables this per-attempt circuit breaker.
	// It counts the *new* content an attempt accumulates — how much the request
	// context grows plus what the model generates — and not the conversation
	// resent on every step. Counting resent history instead makes the limit an
	// implicit step ceiling that shrinks as injected context grows, so a task
	// needing many small tool calls fails while consuming almost nothing.
	MaxTokensPerAttempt    int  `yaml:"max-tokens-per-attempt" json:"max_tokens_per_attempt,omitempty"`
	MaxTokensPerAttemptSet bool `yaml:"-" json:"-"`
	// MaxTurnsWithoutProgress is the no-progress budget on coordinator turns
	// since the last objective criterion advancement (§8.1). Same 0-disables
	// semantics as MaxTokensWithoutProgress. Refs:
	// docs/archive/implementation-plans/generic-task-reliability.md §8.1, WP-12
	MaxTurnsWithoutProgress    int  `yaml:"max-turns-without-progress" json:"max_turns_without_progress,omitempty"`
	MaxTurnsWithoutProgressSet bool `yaml:"-" json:"-"`
	// MaxTasksWithoutProgress is the no-progress budget on tasks created
	// since the last objective criterion advancement (§8.1). Same 0-disables
	// semantics as MaxTokensWithoutProgress. Refs:
	// docs/archive/implementation-plans/generic-task-reliability.md §8.1, WP-12
	MaxTasksWithoutProgress    int  `yaml:"max-tasks-without-progress" json:"max_tasks_without_progress,omitempty"`
	MaxTasksWithoutProgressSet bool `yaml:"-" json:"-"`
	// MaterialReplan controls the check that a task the coordinator
	// dispatches in place of one that failed with replan_required is a
	// structurally different strategy. "warn" (empty) records the comparison
	// and dispatches anyway; "enforce" returns a repeat of the failed
	// strategy to the coordinator; "off" skips the check. warn-only turns
	// enforce into warn.
	MaterialReplan string `yaml:"material-replan" json:"material_replan,omitempty"`
}

// MaterialReplan modes for ReliabilityConfig.MaterialReplan.
const (
	MaterialReplanWarn    = "warn"
	MaterialReplanEnforce = "enforce"
	MaterialReplanOff     = "off"
)

// NormalizeMaterialReplanMode returns the effective mode, or false for a
// value that is not a mode.
func NormalizeMaterialReplanMode(mode string) (string, bool) {
	switch mode = strings.ToLower(strings.TrimSpace(mode)); mode {
	case "":
		return MaterialReplanWarn, true
	case MaterialReplanWarn, MaterialReplanEnforce, MaterialReplanOff:
		return mode, true
	default:
		return "", false
	}
}

// DefaultReliabilityConfig returns default reliability anti-thrashing limits.
// By default, HardEnforcement is true and limits are enforced.
func DefaultReliabilityConfig() ReliabilityConfig {
	return ReliabilityConfig{
		MaxDiagnosticTasksWithoutProgress: 3,
		MaxSameFailureFingerprint:         2,
		MaxRepairsPerCriterion:            2,
		MaxSystemicFailureTasks:           3,
		HardEnforcement:                   true,
		VerifierLintMode:                  VerifierLintError,
		// No-progress budget defaults (§8.1). Sized generously so a healthy
		// run is never tripped, but a run that burns tokens/turns/tasks
		// without any objective criterion advancement is bounded. Refs:
		// docs/archive/implementation-plans/generic-task-reliability.md §8.1, WP-12
		MaxTokensWithoutProgress: 2_000_000,
		MaxTurnsWithoutProgress:  8,
		MaxTasksWithoutProgress:  12,
		// A single runaway agent must not be able to consume the full run
		// budget before the task/round boundary observes it.
		MaxTokensPerAttempt: 500_000,
	}
}

// VerifierLintMode constants for ReliabilityConfig.VerifierLintMode.
// Refs: docs/archive/implementation-plans/generic-task-reliability.md §4.3, WP-02
const (
	VerifierLintError = "error"
	VerifierLintWarn  = "warn"
	VerifierLintOff   = "off"
)

// NormalizeVerifierLintMode returns a valid VerifierLintMode, defaulting
// to "error" when empty or unrecognized. This ensures the transitional
// switch always has a defined value even when YAML omits it.
func NormalizeVerifierLintMode(mode string) string {
	switch mode {
	case VerifierLintError, VerifierLintWarn, VerifierLintOff:
		return mode
	default:
		return VerifierLintError
	}
}

type VerificationType string

const (
	VerifyCommandExit      VerificationType = "command_exit"
	VerifyFileExists       VerificationType = "file_exists"
	VerifyFileAbsent       VerificationType = "file_absent"
	VerifyJSONAssert       VerificationType = "json_assert"
	VerifyToolCallAssert   VerificationType = "tool_call_assert"
	VerifyTaskResultAssert VerificationType = "task_result_assert"
	VerifyTaskOutputAssert VerificationType = "task_output_assert"
	VerifyWorksetComplete  VerificationType = "workset_complete"
)

type VerificationSpec struct {
	Type                    VerificationType      `json:"type,omitempty" yaml:"type,omitempty"`
	Mode                    string                `json:"mode,omitempty" yaml:"mode,omitempty"`
	Command                 string                `json:"command,omitempty" yaml:"command,omitempty"`
	Path                    string                `json:"path,omitempty" yaml:"path,omitempty"`
	Assertions              []JSONAssertion       `json:"assertions,omitempty" yaml:"assertions,omitempty"`
	ToolCallAssertions      []ToolCallAssertion   `json:"tool_call_assertions,omitempty" yaml:"tool-call-assertions,omitempty"`
	TaskResultAssertions    []TaskResultAssertion `json:"task_result_assertions,omitempty" yaml:"task-result-assertions,omitempty"`
	WorksetSourceTask       string                `json:"source_task,omitempty" yaml:"source-task,omitempty"`
	TaskOutputName          string                `json:"output,omitempty" yaml:"output,omitempty"`
	WorksetRequireTerminal  bool                  `json:"require_all_terminal,omitempty" yaml:"require-all-terminal,omitempty"`
	WorksetRequireVerified  bool                  `json:"require_all_verified,omitempty" yaml:"require-all-verified,omitempty"`
	WorksetAcceptedStatuses []string              `json:"accepted_statuses,omitempty" yaml:"accepted-statuses,omitempty"`
	// AssumptionRefs names the decision assumptions this verification checks.
	// It makes the verification a status source for them: passing supports
	// them, failing contradicts them
	// (docs/architecture/decision-runtime.md §18.1).
	AssumptionRefs []string `json:"assumption_refs,omitempty" yaml:"assumption-refs,omitempty"`
}

// TaskOutputAssertion declares a bounded assertion against one runtime-owned
// task output. Path/Equals are retained in the same wire shape for the legacy
// json_assert verifier; Pointer/Op/Value/Input belong to task_output_assert.
// Sharing the assertions field keeps existing manifests source compatible.
type TaskOutputAssertion struct {
	Path    string `json:"path,omitempty" yaml:"path,omitempty"`
	Equals  any    `json:"equals,omitempty" yaml:"equals,omitempty"`
	Pointer string `json:"pointer,omitempty" yaml:"pointer,omitempty"`
	Op      string `json:"op,omitempty" yaml:"op,omitempty"`
	Value   any    `json:"value,omitempty" yaml:"value,omitempty"`
	Input   string `json:"input,omitempty" yaml:"input,omitempty"`
}

func (assertion TaskOutputAssertion) isTaskOutputShape() bool {
	return assertion.Pointer != "" || assertion.Op != "" || assertion.Input != "" || assertion.Value != nil
}

// MarshalJSON preserves json_assert's historical path/equals:null shape while
// keeping task_output_assert entries limited to their own public fields.
func (assertion TaskOutputAssertion) MarshalJSON() ([]byte, error) {
	if assertion.isTaskOutputShape() {
		return json.Marshal(struct {
			Pointer string `json:"pointer"`
			Op      string `json:"op"`
			Value   any    `json:"value,omitempty"`
			Input   string `json:"input,omitempty"`
		}{assertion.Pointer, assertion.Op, assertion.Value, assertion.Input})
	}
	return json.Marshal(struct {
		Path   string `json:"path"`
		Equals any    `json:"equals"`
	}{assertion.Path, assertion.Equals})
}

// MarshalYAML mirrors MarshalJSON for generated compatibility snapshots.
func (assertion TaskOutputAssertion) MarshalYAML() (any, error) {
	if assertion.isTaskOutputShape() {
		return struct {
			Pointer string `yaml:"pointer"`
			Op      string `yaml:"op"`
			Value   any    `yaml:"value,omitempty"`
			Input   string `yaml:"input,omitempty"`
		}{assertion.Pointer, assertion.Op, assertion.Value, assertion.Input}, nil
	}
	return struct {
		Path   string `yaml:"path"`
		Equals any    `yaml:"equals"`
	}{assertion.Path, assertion.Equals}, nil
}

// JSONAssertion is the compatibility name for json_assert entries.
type JSONAssertion = TaskOutputAssertion

// ToolCallAssertion declares a runtime-native assertion against the tool
// calls and results Fantasy already recorded for the current task attempt --
// no team-owned script parsing a serialized transcript. Tool is required;
// InputContains and ResultContains are plain substring matches (not regex) to
// keep the assertion language small and its failure mode predictable. A tool
// call whose Input contains InputContains counts toward MinCount; when
// ResultContains is also set, a matching tool _result_ for the same tool must
// separately reach MinCount too, mirroring "the call happened AND it returned
// what was expected."
type ToolCallAssertion struct {
	Tool           string `json:"tool" yaml:"tool"`
	InputContains  string `json:"input_contains,omitempty" yaml:"input-contains,omitempty"`
	ResultContains string `json:"result_contains,omitempty" yaml:"result-contains,omitempty"`
	MinCount       int    `json:"min_count,omitempty" yaml:"min-count,omitempty"`
}

// TaskResultAssertion declares a bounded assertion against the canonical
// structured TaskResult produced by the worker. Pointer uses RFC 6901 JSON
// Pointer syntax; Op is one of exists, non_empty, equals, min_items, or
// contains_scalar, equals_projection or equals_by_items. equals_projection takes a bounded
// object value with pointer, fields, and optional allow_missing.
// equals_by_items takes {pointer, empty, non_empty} with explicit string labels.
type TaskResultAssertion struct {
	Pointer string `json:"pointer" yaml:"pointer"`
	Op      string `json:"op" yaml:"op"`
	Value   any    `json:"value,omitempty" yaml:"value,omitempty"`
}

type AcceptanceSpec struct {
	Commands          []string `yaml:"commands" json:"commands,omitempty"`
	RequiredArtifacts []string `yaml:"required-artifacts" json:"required_artifacts,omitempty"`
	RequiredWorkers   []string `yaml:"required-workers" json:"required_workers,omitempty"`
	// RequiredWorkersAcceptGaps lets a completed_with_gaps typed result satisfy
	// RequiredWorkers. Research teams opt in: a worker that finished its search
	// and recorded an inaccessible source has completed its stage. The default
	// accepts success only, which staged coding workflows rely on.
	RequiredWorkersAcceptGaps bool                  `yaml:"required-workers-accept-gaps" json:"required_workers_accept_gaps,omitempty"`
	RequireNoUnresolvedTasks  bool                  `yaml:"require-no-unresolved-tasks" json:"require_no_unresolved_tasks,omitempty"`
	Mode                      string                `yaml:"mode,omitempty" json:"mode,omitempty"`
	Verifications             []VerificationSpec    `yaml:"verifications" json:"verifications,omitempty"`
	Criteria                  []AcceptanceCriterion `yaml:"criteria" json:"criteria,omitempty"`
}

// AcceptanceCriterion is a stable, named acceptance requirement. Existing
// commands/verifications remain supported and are translated by the team
// package for backward compatibility.
type AcceptanceCriterion struct {
	ID        string           `yaml:"id" json:"id"`
	Required  bool             `yaml:"required" json:"required"`
	DependsOn []string         `yaml:"depends-on" json:"depends_on,omitempty"`
	Verify    VerificationSpec `yaml:"verify" json:"verify"`
}

// OpenAICompatibleProvider is a provider backed by an OpenAI-compatible
// chat-completions or Responses endpoint. It has no vendor-specific
// behavior, so it can connect to Ollama, Lemonade, llama.cpp, LM Studio,
// vLLM, or another compatible local server.
type OpenAICompatibleProvider struct {
	provider        fantasy.Provider
	apiProtocol     APIProtocolResolution
	baseURL         string
	apiKey          string
	name            string
	defaultProvider bool
	boundaryURL     string
	boundaryClient  *http.Client
	proxyMu         sync.RWMutex
}

func NewOpenAICompatibleProvider(baseURL, apiKey, name string) (*OpenAICompatibleProvider, error) {
	return newConfiguredOpenAICompatibleProvider(baseURL, apiKey, name, "")
}

func newOpenAICompatProvider(baseURL, apiKey, name string, client *http.Client) (fantasy.Provider, error) {
	resolution, _ := ResolveAPIProtocol("")
	return newOpenAICompatProviderWithProtocol(baseURL, apiKey, name, client, resolution)
}

// OllamaProvider is retained as a source-compatible alias for integrations
// that used the old exported name. New code should use
// OpenAICompatibleProvider.
type OllamaProvider = OpenAICompatibleProvider

// NewOllamaProvider is retained for source compatibility. It now creates the
// same vendor-neutral OpenAI-compatible provider as NewOpenAICompatibleProvider.
func NewOllamaProvider(baseURL, apiKey, name string) (*OpenAICompatibleProvider, error) {
	return NewOpenAICompatibleProvider(baseURL, apiKey, name)
}

func (p *OpenAICompatibleProvider) LanguageModel(ctx context.Context, modelID string) (fantasy.LanguageModel, error) {
	model := p.modelName(modelID)
	baseURL, client, boundary := p.effectiveBaseURL()
	resolution := p.apiProtocol
	if resolution.Effective == "" {
		resolution, _ = ResolveAPIProtocol("")
	}
	provider := p.provider
	if boundary {
		var err error
		provider, err = newOpenAICompatProviderWithProtocol(baseURL, p.apiKey, p.name, client, resolution)
		if err != nil {
			return nil, err
		}
	}
	inner, err := provider.LanguageModel(ctx, model)
	if err != nil {
		return nil, err
	}
	return &protocolLanguageModel{LanguageModel: inner, resolution: resolution}, nil
}

func (p *OpenAICompatibleProvider) modelName(modelID string) string {
	prefix, model := ParseModelProvider(modelID)
	if prefix == "" || prefix == p.name || canonicalProviderName(prefix) == canonicalProviderName(p.name) || p.defaultProvider {
		if prefix == "" {
			return modelID
		}
		return model
	}
	return modelID
}

// effectiveBaseURL snapshots the endpoint owned by this provider. The
// invocation proxy is selected while active; otherwise requests use the
// provider's configured endpoint. baseURL is never mutated when the proxy
// lifecycle changes.
func (p *OpenAICompatibleProvider) effectiveBaseURL() (string, *http.Client, bool) {
	if p == nil {
		return "", nil, false
	}
	p.proxyMu.RLock()
	defer p.proxyMu.RUnlock()
	if p.boundaryURL != "" {
		return p.boundaryURL, p.boundaryClient, true
	}
	return p.baseURL, nil, false
}

func (p *OpenAICompatibleProvider) setProxyURL(proxyURL string) {
	p.setBoundary(proxyURL, nil)
}

func (p *OpenAICompatibleProvider) setBoundary(endpoint string, client *http.Client) {
	if p == nil {
		return
	}
	p.proxyMu.Lock()
	p.boundaryURL = endpoint
	p.boundaryClient = client
	p.proxyMu.Unlock()
}

// ListModelNames queries the provider's OpenAI-compatible /models endpoint
// and returns the available model names (without provider prefix). Returns an
// error when the endpoint is unreachable or unsupported; callers should treat
// that as "cannot validate", not as "model missing".
func (p *OpenAICompatibleProvider) ListModelNames(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, llmtimeout.Provider(5*time.Second))
	defer cancel()
	baseURL, boundaryClient, _ := p.effectiveBaseURL()
	url := strings.TrimRight(baseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build models request: %w", err)
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	client := boundaryClient
	if client == nil {
		client = &http.Client{Timeout: llmtimeout.Provider(5 * time.Second)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query %s: status %s", url, resp.Status)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}
	names := make([]string, 0, len(payload.Data))
	for _, m := range payload.Data {
		if m.ID != "" {
			names = append(names, m.ID)
		}
	}
	return names, nil
}

// ModelExists asks the provider's OpenAI-compatible GET /models/{model}
// endpoint whether it serves one model. Ollama answers it for cloud models
// (for example "glm-5.3-flash:cloud") that are usable but not pulled, which
// the /models list omits. Only an explicit 404 reports false; any other
// failure is an error, which callers treat as "cannot validate".
func (p *OpenAICompatibleProvider) ModelExists(ctx context.Context, model string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, llmtimeout.Provider(5*time.Second))
	defer cancel()
	baseURL, boundaryClient, _ := p.effectiveBaseURL()
	endpoint := strings.TrimRight(baseURL, "/") + "/models/" + url.PathEscape(model)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("build model request: %w", err)
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	client := boundaryClient
	if client == nil {
		client = &http.Client{Timeout: llmtimeout.Provider(5 * time.Second)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("query model %q: %w", model, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("query model %q: status %s", model, resp.Status)
	}
}

// ProviderContextProbeTimeout bounds a single model metadata probe so an
// unreachable or slow endpoint cannot stall team startup; callers still
// control the overall deadline via ctx.
const ProviderContextProbeTimeout = 3 * time.Second

// OllamaShowContextTimeout is retained for source compatibility. Context
// discovery now uses the provider-neutral OpenAI-compatible /models endpoint.
const OllamaShowContextTimeout = ProviderContextProbeTimeout

// ContextCapacity is the provider-neutral context capacity advertised for one
// model. Advertised is deliberately distinct from an observed runtime limit:
// local servers may expose a hardware-dependent effective window that is
// smaller than their model metadata.
type ContextCapacity struct {
	ModelID       string
	ContextWindow int
	Source        string
}

const (
	ContextCapacitySourceMetadata = "provider_metadata"
	ContextCapacitySourceObserved = "provider_observed"
)

// DetectProviderContextCapacity queries the OpenAI-compatible /models endpoint
// for modelName's advertised context capacity. Providers may expose the field
// as max_context_window (used by Lemonade), context_length, or
// max_input_tokens. A provider that omits metadata returns a zero capacity,
// allowing callers to use a static or learned runtime fallback.
func DetectProviderContextCapacity(ctx context.Context, baseURL, apiKey, modelName string) (ContextCapacity, error) {
	url := strings.TrimRight(baseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ContextCapacity{}, fmt.Errorf("build /models request: %w", err)
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	client := &http.Client{Timeout: llmtimeout.Provider(ProviderContextProbeTimeout)}
	resp, err := client.Do(req)
	if err != nil {
		return ContextCapacity{}, fmt.Errorf("query %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ContextCapacity{}, fmt.Errorf("query %s: status %s", url, resp.Status)
	}
	var payload struct {
		Data []struct {
			ID               string `json:"id"`
			MaxContextWindow int    `json:"max_context_window"`
			ContextLength    int    `json:"context_length"`
			MaxInputTokens   int    `json:"max_input_tokens"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ContextCapacity{}, fmt.Errorf("decode /models response: %w", err)
	}
	for _, model := range payload.Data {
		if model.ID != modelName {
			continue
		}
		window := model.MaxContextWindow
		if window <= 0 {
			window = model.ContextLength
		}
		if window <= 0 {
			window = model.MaxInputTokens
		}
		if window <= 0 {
			return ContextCapacity{ModelID: modelName}, nil
		}
		return ContextCapacity{ModelID: modelName, ContextWindow: window, Source: ContextCapacitySourceMetadata}, nil
	}
	return ContextCapacity{ModelID: modelName}, nil
}

// DetectProviderContextLength is retained for callers that only need the
// numeric advertised window.
func DetectProviderContextLength(ctx context.Context, baseURL, apiKey, modelName string) (int, error) {
	capacity, err := DetectProviderContextCapacity(ctx, baseURL, apiKey, modelName)
	if err != nil {
		return 0, err
	}
	return capacity.ContextWindow, nil
}

// DetectOllamaContextLength is retained for compatibility and now delegates
// to the provider-neutral /models metadata probe.
func DetectOllamaContextLength(ctx context.Context, baseURL, apiKey, modelName string) (int, error) {
	return DetectProviderContextLength(ctx, baseURL, apiKey, modelName)
}

// ParseModelProvider extracts the provider prefix and model name from a model ID.
// "ollama/qwen3:8b" → ("ollama", "qwen3:8b")
// "qwen3:8b" → ("", "qwen3:8b")
func ParseModelProvider(modelID string) (provider, modelName string) {
	if idx := strings.Index(modelID, "/"); idx >= 0 {
		return modelID[:idx], modelID[idx+1:]
	}
	return "", modelID
}

// ProviderManager manages multiple OpenAI-compatible providers, one per
// provider prefix.
// It lazy-initializes providers on first use based on the model ID prefix.
type ProviderManager struct {
	quota                      *ollamaquota.Engine
	defaultProvider            *OpenAICompatibleProvider
	fallbackURL                string
	fallbackAPIKey             string
	providers                  map[string]*OpenAICompatibleProvider
	configs                    map[string]config.ProviderConfig
	mu                         sync.RWMutex
	invocationProxyLifecycleMu sync.Mutex
	invocationProxies          map[string]providerproxy.Boundary
	invocationReleased         chan struct{}
	startProcessBoundary       func(context.Context, string, providerproxy.Config) (providerproxy.Boundary, error)
	startInProcessBoundary     func(context.Context, providerproxy.Config) (providerproxy.Boundary, error)
	boundaryFactory            ProviderBoundaryFactory
}

// ProviderBoundaryFactory supplies a trusted, owned transport for one provider
// in an invocation. An error is terminal: an injected transport never falls back
// to a network proxy. It must implement synchronous Abort/Stop and return a
// non-nil client whose transport cannot escape the owned boundary.
type ProviderBoundaryFactory func(context.Context, string, providerproxy.Config) (providerproxy.Boundary, error)

// NewProviderManagerWithBoundaryFactory installs a transport at construction,
// before any provider can be used. The ordinary constructor retains its proxy
// behavior. This is a code dependency, not a model-authored configuration field.
func NewProviderManagerWithBoundaryFactory(defaultURL, defaultKey string, providerConfigs map[string]config.ProviderConfig, factory ProviderBoundaryFactory) (*ProviderManager, error) {
	if factory == nil {
		return nil, errors.New("provider boundary factory is required")
	}
	pm, err := NewProviderManager(defaultURL, defaultKey, providerConfigs)
	if err != nil {
		return nil, err
	}
	pm.boundaryFactory = factory
	return pm, nil
}

type providerTarget struct {
	name        string
	upstreamURL string
	apiKey      string
}

// providerConfigEquivalence is used only when admitting aliases for the same
// provider. ProviderURL uses cache identity semantics here; the original
// invocation URL remains in the selected ProviderConfig and providerTarget.
type providerConfigEquivalence struct {
	providerURL       string
	providerAPIKey    string
	apiProtocol       string
	introspectionType string
	insecure          bool
	maxConcurrent     int
}

func providerConfigEquivalenceOf(providerConfig config.ProviderConfig) providerConfigEquivalence {
	providerURL := providerConfig.ProviderURL
	if normalizedURL, err := providerintrospection.NormalizeBaseURL(providerURL); err == nil {
		providerURL = normalizedURL
	}
	return providerConfigEquivalence{
		providerURL:       providerURL,
		providerAPIKey:    providerConfig.ProviderAPIKey,
		apiProtocol:       providerConfig.APIProtocol,
		introspectionType: providerConfig.IntrospectionType,
		insecure:          providerConfig.Insecure,
		maxConcurrent:     providerConfig.MaxConcurrent,
	}
}

func providerConfigsEquivalent(left, right config.ProviderConfig) bool {
	return providerConfigEquivalenceOf(left) == providerConfigEquivalenceOf(right)
}

// preferProviderConfig selects the stable representative for equivalent
// aliases. The exact canonical key wins; aliases without that spelling use
// lexical order so map iteration cannot affect the invocation URL retained.
func preferProviderConfig(candidateName, currentName, canonicalName string) bool {
	candidateExact := candidateName == canonicalName
	currentExact := currentName == canonicalName
	if candidateExact != currentExact {
		return candidateExact
	}
	return candidateName < currentName
}

func canonicalProviderName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "local") || strings.EqualFold(name, "ollama") {
		return "local"
	}
	return name
}

func NewProviderManager(defaultURL, defaultKey string, providerConfigs map[string]config.ProviderConfig) (*ProviderManager, error) {
	canonicalConfigs := make(map[string]config.ProviderConfig, len(providerConfigs))
	canonicalConfigNames := make(map[string]string, len(providerConfigs))
	var (
		explicitLocalConfig config.ProviderConfig
		explicitLocalName   string
		hasExplicitLocal    bool
		ollamaConfig        config.ProviderConfig
		ollamaConfigName    string
		hasOllamaConfig     bool
	)
	// Same-tier aliases must have the same normalized configuration. Keep the
	// local tiers separate until all entries have been checked so map iteration
	// order cannot select an effective provider target.
	for name, providerConfig := range providerConfigs {
		if err := providerConfig.Validate(); err != nil {
			return nil, fmt.Errorf("invalid provider %q: %w", name, err)
		}
		providerConfig.APIProtocol, _ = config.NormalizeAPIProtocol(providerConfig.APIProtocol)
		canonicalName := canonicalProviderName(name)
		providerConfig.IntrospectionType = strings.ToLower(strings.TrimSpace(providerConfig.IntrospectionType))
		if providerConfig.IntrospectionType == "" {
			if canonicalName == "local" {
				providerConfig.IntrospectionType = "ollama"
			} else {
				providerConfig.IntrospectionType = "openai-compatible"
			}
		}
		if canonicalName == "local" {
			if strings.EqualFold(strings.TrimSpace(name), "local") {
				if hasExplicitLocal && !providerConfigsEquivalent(explicitLocalConfig, providerConfig) {
					return nil, conflictingProviderAliasError(canonicalName, explicitLocalName, name)
				}
				if !hasExplicitLocal || preferProviderConfig(name, explicitLocalName, canonicalName) {
					explicitLocalConfig = providerConfig
					explicitLocalName = name
					hasExplicitLocal = true
				}
			} else {
				if hasOllamaConfig && !providerConfigsEquivalent(ollamaConfig, providerConfig) {
					return nil, conflictingProviderAliasError(canonicalName, ollamaConfigName, name)
				}
				if !hasOllamaConfig || preferProviderConfig(name, ollamaConfigName, "ollama") {
					ollamaConfig = providerConfig
					ollamaConfigName = name
					hasOllamaConfig = true
				}
			}
			continue
		}
		if existing, ok := canonicalConfigs[canonicalName]; ok && !providerConfigsEquivalent(existing, providerConfig) {
			return nil, conflictingProviderAliasError(canonicalName, canonicalConfigNames[canonicalName], name)
		}
		if currentName, ok := canonicalConfigNames[canonicalName]; !ok || preferProviderConfig(name, currentName, canonicalName) {
			canonicalConfigs[canonicalName] = providerConfig
			canonicalConfigNames[canonicalName] = name
		}
	}
	// "ollama" was the historical qualifier for the default local provider.
	// An explicit local entry always takes precedence when both tiers exist.
	if hasOllamaConfig {
		canonicalConfigs["local"] = ollamaConfig
	}
	if hasExplicitLocal {
		canonicalConfigs["local"] = explicitLocalConfig
	}
	// Keep the original default target for non-local providers that inherit a
	// missing URL or key. The provider exposed as the local default must instead
	// be constructed from the fully resolved canonical local target.
	fallbackProvider, err := NewOpenAICompatibleProvider(defaultURL, defaultKey, "local")
	if err != nil {
		return nil, fmt.Errorf("failed to create default provider: %w", err)
	}
	localTarget := providerTarget{
		name:        "local",
		upstreamURL: fallbackProvider.baseURL,
		apiKey:      fallbackProvider.apiKey,
	}
	if cfg, ok := canonicalConfigs["local"]; ok {
		if cfg.ProviderURL != "" {
			localTarget.upstreamURL = cfg.ProviderURL
		}
		if cfg.ProviderAPIKey != "" {
			localTarget.apiKey = cfg.ProviderAPIKey
		}
	}
	defaultProv, err := newConfiguredOpenAICompatibleProvider(localTarget.upstreamURL, localTarget.apiKey, "local", canonicalConfigs["local"].APIProtocol)
	if err != nil {
		return nil, fmt.Errorf("failed to create canonical local provider: %w", err)
	}
	defaultProv.defaultProvider = true
	return &ProviderManager{
		defaultProvider:   defaultProv,
		fallbackURL:       fallbackProvider.baseURL,
		fallbackAPIKey:    fallbackProvider.apiKey,
		providers:         make(map[string]*OpenAICompatibleProvider),
		configs:           canonicalConfigs,
		invocationProxies: make(map[string]providerproxy.Boundary),
		startProcessBoundary: func(ctx context.Context, executable string, cfg providerproxy.Config) (providerproxy.Boundary, error) {
			return providerproxy.Start(ctx, executable, cfg)
		},
		startInProcessBoundary: func(ctx context.Context, cfg providerproxy.Config) (providerproxy.Boundary, error) {
			return providerproxy.StartInProcess(ctx, cfg)
		},
	}, nil
}

func conflictingProviderAliasError(canonicalName, firstName, secondName string) error {
	return fmt.Errorf("conflicting provider aliases %q and %q canonicalize to %q with different configurations", firstName, secondName, canonicalName)
}

// StartInvocationProxy starts one Hufu-owned proxy per configured provider.
// Fantasy clients created after this call connect only to the proxy, so the
// coordinator can kill and reap the process group when a provider ignores
// context cancellation. Startup is fail-closed: callers must not run a
// provider invocation without this ownership boundary.
func (pm *ProviderManager) StartInvocationProxy(ctx context.Context, executable string) error {
	if pm == nil {
		return fmt.Errorf("provider manager unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Serialize the complete start/abort lifecycle, including synchronous
	// proxy Close/Wait. Clearing the map before Wait is not sufficient: a new
	// invocation must not start while the previous process group is still
	// being reaped.
	pm.invocationProxyLifecycleMu.Lock()
	defer pm.invocationProxyLifecycleMu.Unlock()
	for {
		pm.mu.RLock()
		active := len(pm.invocationProxies) > 0
		released := pm.invocationReleased
		pm.mu.RUnlock()
		if !active {
			break
		}
		pm.invocationProxyLifecycleMu.Unlock()
		select {
		case <-ctx.Done():
			pm.invocationProxyLifecycleMu.Lock()
			return fmt.Errorf("wait for provider boundary ownership: %w", ctx.Err())
		case <-released:
			pm.invocationProxyLifecycleMu.Lock()
		}
	}
	pm.mu.Lock()
	targets := pm.effectiveProviderTargetsLocked()
	pm.mu.Unlock()

	startProcessBoundary := pm.startProcessBoundary
	if startProcessBoundary == nil {
		startProcessBoundary = func(ctx context.Context, executable string, cfg providerproxy.Config) (providerproxy.Boundary, error) {
			return providerproxy.Start(ctx, executable, cfg)
		}
	}
	startInProcessBoundary := pm.startInProcessBoundary
	if startInProcessBoundary == nil {
		startInProcessBoundary = func(ctx context.Context, cfg providerproxy.Config) (providerproxy.Boundary, error) {
			return providerproxy.StartInProcess(ctx, cfg)
		}
	}
	created := make(map[string]providerproxy.Boundary)
	start := func(name, rawURL, key string) error {
		cfg := providerproxy.Config{UpstreamURL: rawURL, APIKey: key}
		var proxy providerproxy.Boundary
		var err error
		if pm.boundaryFactory != nil {
			proxy, err = pm.boundaryFactory(ctx, name, cfg)
		} else {
			proxy, err = startProcessBoundary(ctx, executable, cfg)
		}
		if pm.boundaryFactory == nil && err != nil && errors.Is(err, providerproxy.ErrListenerUnavailable) {
			proxy, err = startInProcessBoundary(ctx, cfg)
			if err != nil {
				return fmt.Errorf("provider %q hard-abort boundary fallback: %w", name, err)
			}
		}
		if err != nil {
			if proxy != nil {
				_ = proxy.Abort()
			}
			return fmt.Errorf("provider %q hard-abort boundary: %w", name, err)
		}
		if pm.boundaryFactory != nil && (proxy == nil || proxy.URL() == "" || proxy.HTTPClient() == nil || proxy.HTTPClient().Transport == nil) {
			if proxy != nil {
				_ = proxy.Abort()
			}
			return fmt.Errorf("provider %q factory returned an incomplete owned boundary", name)
		}
		created[name] = proxy
		return nil
	}
	if err := start(targets[0].name, targets[0].upstreamURL, targets[0].apiKey); err != nil {
		for _, boundary := range created {
			_ = boundary.Abort()
		}
		return err
	}
	for _, target := range targets[1:] {
		if err := start(target.name, target.upstreamURL, target.apiKey); err != nil {
			for _, boundary := range created {
				_ = boundary.Abort()
			}
			return err
		}
	}
	pm.mu.Lock()
	pm.invocationProxies = created
	pm.invocationReleased = make(chan struct{})
	for name, boundary := range created {
		if name == "local" {
			pm.defaultProvider.setBoundary(boundary.URL(), boundary.HTTPClient())
		}
		if p, ok := pm.providers[name]; ok {
			p.setBoundary(boundary.URL(), boundary.HTTPClient())
		}
	}
	pm.mu.Unlock()
	return nil
}

func (pm *ProviderManager) effectiveProviderTargetLocked(name string) providerTarget {
	name = canonicalProviderName(name)
	target := providerTarget{
		name:        name,
		upstreamURL: pm.fallbackURL,
		apiKey:      pm.fallbackAPIKey,
	}
	if cfg, ok := pm.configs[name]; ok {
		if cfg.ProviderURL != "" {
			target.upstreamURL = cfg.ProviderURL
		}
		if cfg.ProviderAPIKey != "" {
			target.apiKey = cfg.ProviderAPIKey
		}
	}
	return target
}

func (pm *ProviderManager) effectiveProviderTargetsLocked() []providerTarget {
	targets := []providerTarget{pm.effectiveProviderTargetLocked("local")}
	for name := range pm.configs {
		if name != "local" {
			targets = append(targets, pm.effectiveProviderTargetLocked(name))
		}
	}
	return targets
}

// AbortInvocationProxy synchronously kills and reaps every proxy owner. It
// is safe to call more than once and is the watchdog's hard-abort operation.
func (pm *ProviderManager) AbortInvocationProxy() error {
	if pm == nil {
		return nil
	}
	pm.invocationProxyLifecycleMu.Lock()
	defer pm.invocationProxyLifecycleMu.Unlock()
	pm.mu.Lock()
	boundaries := make(map[string]providerproxy.Boundary, len(pm.invocationProxies))
	for name, boundary := range pm.invocationProxies {
		boundaries[name] = boundary
	}
	pm.invocationProxies = make(map[string]providerproxy.Boundary)
	released := pm.invocationReleased
	pm.invocationReleased = nil
	pm.defaultProvider.setBoundary("", nil)
	for _, p := range pm.providers {
		p.setBoundary("", nil)
	}
	pm.mu.Unlock()
	var joined error
	for _, boundary := range boundaries {
		joined = errors.Join(joined, boundary.Abort())
	}
	if released != nil {
		close(released)
	}
	return joined
}

func (pm *ProviderManager) StopInvocationProxy() error { return pm.AbortInvocationProxy() }

// GetProvider returns the OpenAI-compatible provider for the given modelID, and the
// stripped model name (without the provider prefix). Unknown providers
// fall back to the configured default local provider.
func (pm *ProviderManager) GetProvider(modelID string) *OpenAICompatibleProvider {
	name := pm.effectiveProviderKey(modelID)
	if name == "local" {
		return pm.defaultProvider
	}

	// Fast path: check cache with read lock
	pm.mu.RLock()
	if p, ok := pm.providers[name]; ok {
		pm.mu.RUnlock()
		return p
	}
	pm.mu.RUnlock()

	// Slow path: maybe initialize
	pm.mu.Lock()
	defer pm.mu.Unlock()
	// Double-check after acquiring write lock
	if p, ok := pm.providers[name]; ok {
		return p
	}

	// Check for per-provider config
	_, hasCfg := pm.configs[name]
	if hasCfg {
		target := pm.effectiveProviderTargetLocked(name)
		p, err := newConfiguredOpenAICompatibleProvider(target.upstreamURL, target.apiKey, target.name, pm.configs[name].APIProtocol)
		if err == nil {
			if boundary, ok := pm.invocationProxies[name]; ok {
				p.setBoundary(boundary.URL(), boundary.HTTPClient())
			}
			pm.providers[name] = p
			return p
		}
	}
	// Fall back to default provider
	if boundary, ok := pm.invocationProxies["local"]; ok {
		pm.defaultProvider.setBoundary(boundary.URL(), boundary.HTTPClient())
	}
	return pm.defaultProvider
}

// DefaultProvider returns the configured default local provider.
func (pm *ProviderManager) DefaultProvider() *OpenAICompatibleProvider {
	return pm.defaultProvider
}

// Name returns the provider's configured prefix name (for example
// "local" or "lemonade").
func (p *OpenAICompatibleProvider) Name() string {
	return p.name
}

type AgentConfig struct {
	Def              *AgentDef
	TeamConfig       *TeamConfig
	WorkDir          string
	MaxSteps         int
	PrepareStep      fantasy.PrepareStepFunction
	Admission        RequestAdmission
	AdmissionContext ProviderAdmissionContext
	// StructuredResponse uses a data-only provider function instead of work tools.
	StructuredResponse *StructuredResponseConfig
	// InvocationModelID is the selected model for this concrete agent
	// invocation. It may differ from Def.Generation.Model during retry,
	// repair, rescue, direct, or subagent execution.
	InvocationModelID string
}

func resolveMaxSteps(agentSteps, teamSteps int) int {
	if agentSteps > 0 {
		return agentSteps
	}
	if teamSteps > 0 {
		return teamSteps
	}
	return DefaultMaxSteps
}

func CreateAgent(ctx context.Context, provider *OpenAICompatibleProvider, cfg AgentConfig, agentTools []fantasy.AgentTool) (fantasy.Agent, error) {
	modelStr := cfg.InvocationModelID
	if modelStr == "" {
		modelStr = cfg.Def.Generation.Model
	}
	if modelStr == "" {
		modelStr = cfg.TeamConfig.Generation.Model
	}
	if modelStr == "" {
		return nil, fmt.Errorf("no model specified for agent %q\n  Set --model <name>, add 'model:' to your team's team.yaml, or add 'model:' to ~/.config/hufu/hufu.yaml\n  Run 'hufu doctor' to see which model is currently resolved", cfg.Def.Name)
	}

	lm, err := provider.LanguageModel(ctx, modelStr)
	if err != nil {
		return nil, fmt.Errorf("failed to create language model for %q: %w", cfg.Def.Name, err)
	}
	lm = NewAdmittedLanguageModelWithContext(modelStr, lm, cfg.Admission, cfg.AdmissionContext)
	if cfg.StructuredResponse != nil {
		if len(agentTools) != 0 {
			return nil, fmt.Errorf("structured response cannot register executable tools")
		}
		lm, err = newStructuredResponseModel(lm, cfg.StructuredResponse)
		if err != nil {
			return nil, err
		}
	}

	opts := []fantasy.AgentOption{
		fantasy.WithSystemPrompt(cfg.Def.System),
		fantasy.WithTools(providerToolsWithOwnedSchemas(agentTools)...),
		// Hufu owns provider-request resends and task retries so every attempt
		// passes admission, accounting, deadlines and the recovery policy.
		// SDK retries would hide requests from those boundaries or replay a
		// partially observed stream outside Hufu's explicit safety checks.
		fantasy.WithMaxRetries(0),
		// Recovers tool calls whose arguments got corrupted by a streaming
		// provider concatenating two parallel tool calls' JSON deltas into one
		// buffer. Only takes effect for agent.Generate() callers (RunAgent,
		// sidecar) — the coordinator's streaming tool-call loop sets this same
		// function directly on its AgentStreamCall instead, since fantasy 0.41
		// reads AgentStreamCall.RepairToolCall there, not this agent-level
		// default. See internal/team/coordinator_task_run.go.
		fantasy.WithRepairToolCall(RepairConcatenatedToolCall),
	}
	if cfg.PrepareStep != nil {
		opts = append(opts, fantasy.WithPrepareStep(cfg.PrepareStep))
	}

	if maxTokens := parseModelInt(cfg.Def.Generation.MaxTokens, cfg.TeamConfig.Generation.MaxTokens); maxTokens > 0 {
		opts = append(opts, fantasy.WithMaxOutputTokens(int64(maxTokens)))
	}
	if temp := parseModelFloat(cfg.Def.Generation.Temperature, cfg.TeamConfig.Generation.Temperature); temp >= 0 {
		opts = append(opts, fantasy.WithTemperature(temp))
	}
	if topP := parseModelFloat(cfg.Def.Generation.TopP, cfg.TeamConfig.Generation.TopP); topP >= 0 {
		opts = append(opts, fantasy.WithTopP(topP))
	}
	if topK := parseModelInt(cfg.Def.Generation.TopK, cfg.TeamConfig.Generation.TopK); topK > 0 {
		if OpenAICompatCapabilities.TopK {
			opts = append(opts, fantasy.WithTopK(int64(topK)))
		} else {
			warnUnsupportedSamplerOnce(cfg.Def.Name, "top-k")
		}
	}
	if effort := cfg.Def.ReasoningEffortForModel(provider.Name(), provider.modelName(modelStr), cfg.TeamConfig.Generation.ReasoningEffort); ValidReasoningEfforts[effort] {
		opts = append(opts, fantasy.WithProviderOptions(ReasoningEffortProviderOptions(lm, effort)))
	}

	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = resolveMaxSteps(cfg.Def.MaxSteps, cfg.TeamConfig.MaxSteps)
	}
	if maxSteps > 0 {
		opts = append(opts, fantasy.WithStopConditions(fantasy.StepCountIs(maxSteps)))
	}

	return fantasy.NewAgent(lm, opts...), nil
}

func RunAgent(ctx context.Context, agent fantasy.Agent, prompt string) (string, error) {
	result, err := agent.Generate(ctx, fantasy.AgentCall{
		Prompt: prompt,
	})
	if err != nil {
		return "", err
	}
	return result.Response.Content.Text(), nil
}

var alwaysIncludeTools = map[string]bool{
	"request_agent": true,
	"todo":          true,
	"random":        true,
	"memory_query":  true,
	"team_info":     true,
}

// IsAlwaysIncludedTool reports whether SelectTools may add name even when an
// agent did not declare it. Coordinators use this at stricter task contract
// boundaries to distinguish an implicit convenience from an explicit grant.
func IsAlwaysIncludedTool(name string) bool {
	return alwaysIncludeTools[strings.TrimSpace(name)]
}

// impliedTools maps a tool to companions that should be granted alongside it
// automatically. wait_for runs the exact same command through the exact same
// consent check and sudo allowlist as bash/sudo — it is a single tool call
// that replaces an LLM-driven sleep-and-recheck loop, not a new capability.
// A real run burned dozens of round trips on "sleep 5 && check status"
// because wait_for existed but no team.yaml opted into it; expanding the
// implication here means every team gets it the moment it grants bash or
// sudo, with no YAML to remember to update.
var impliedTools = map[string][]string{
	"bash":     {"wait_for"},
	"sudo":     {"wait_for"},
	"terminal": {"terminal_start", "terminal_write", "terminal_read", "terminal_wait", "terminal_close", "terminal_list", "terminal_reconcile"},
}

// ExpandImpliedTools appends tools implied by ones already present in a
// comma-separated tool list (see impliedTools), skipping tools already
// listed. An empty or "all" list is returned unchanged: it already grants
// everything. Call this wherever an agent's tool string is first assembled
// (team.yaml agent frontmatter, the default team, CLI-provided lists) so
// SelectTools and the runtime permission allowlist — which both consume the
// same string — see the expansion for free.
func ExpandImpliedTools(toolNames string) string {
	if toolNames == "" || toolNames == "all" {
		return toolNames
	}
	fields := strings.Split(toolNames, ",")
	have := make(map[string]bool, len(fields))
	for _, t := range fields {
		have[strings.TrimSpace(t)] = true
	}
	var add []string
	for _, t := range fields {
		for _, implied := range impliedTools[strings.TrimSpace(t)] {
			if !have[implied] {
				have[implied] = true
				add = append(add, implied)
			}
		}
	}
	if len(add) == 0 {
		return toolNames
	}
	return toolNames + "," + strings.Join(add, ",")
}

func SelectTools(allTools []fantasy.AgentTool, toolNames string) []fantasy.AgentTool {
	available := make([]string, 0, len(allTools))
	for _, t := range allTools {
		if t != nil {
			available = append(available, t.Info().Name)
		}
	}
	selectedNames := SelectToolNames(available, toolNames)
	selectedSet := make(map[string]bool, len(selectedNames))
	for _, name := range selectedNames {
		selectedSet[name] = true
	}
	selected := make([]fantasy.AgentTool, 0, len(selectedNames))
	for _, t := range allTools {
		if t != nil && selectedSet[t.Info().Name] {
			selected = append(selected, t)
		}
	}
	return selected
}

// SelectToolNames is the handler-free counterpart of SelectTools. Keeping the
// declaration, implicit alias, and always-included behavior here lets offline
// contract inspection use exactly the same grant semantics as runtime tool
// construction without instantiating a tool implementation.
func SelectToolNames(available []string, toolNames string) []string {
	if toolNames == "" || toolNames == "all" {
		selected := dedupeNames(available)
		filtered := selected[:0]
		for _, name := range selected {
			if name != "web_search" && name != "web_fetch" && name != tools.ArtifactViewToolName {
				filtered = append(filtered, name)
			}
		}
		return filtered
	}
	requested := make(map[string]bool)
	for name := range strings.SplitSeq(toolNames, ",") {
		requested[strings.TrimSpace(name)] = true
	}
	selected := make([]string, 0, len(available))
	seen := make(map[string]bool, len(available))
	for _, name := range available {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		if requested[name] || alwaysIncludeTools[name] || name == "view" && requested["read"] || name == "glob" && requested["find"] {
			seen[name] = true
			selected = append(selected, name)
		}
	}
	return selected
}

func dedupeNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	result := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		result = append(result, name)
	}
	return result
}

// EffectiveToolNames returns the names of the tools SelectTools would hand to a
// model for toolNames. It is the authoritative answer to "what can this agent
// see?", and therefore the authoritative input to the runtime permission
// allowlist: a tool the model is shown but not granted is a trap, because the
// stream authorization gate aborts the whole attempt when the model calls it.
//
// Deriving the allowlist from this function instead of from the declared tool
// string is what keeps alwaysIncludeTools (which SelectTools forces in
// regardless of the declaration) from being silently unauthorized.
func EffectiveToolNames(allTools []fantasy.AgentTool, toolNames string) []string {
	selected := SelectTools(allTools, toolNames)
	names := make([]string, 0, len(selected))
	for _, t := range selected {
		if name := strings.TrimSpace(t.Info().Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// ResolveMaxSteps exposes the agent/team step-budget precedence so callers that
// need the number before CreateAgent runs (for example to reserve
// result-finalization headroom) compute the same value the agent will use.
func ResolveMaxSteps(agentSteps, teamSteps int) int {
	return resolveMaxSteps(agentSteps, teamSteps)
}

func BuildAllAgentTools(workDir string, opts ...tools.ToolOption) []fantasy.AgentTool {
	allOpts := append([]tools.ToolOption{tools.WithWorkDir(workDir)}, opts...)
	return tools.AllTools(allOpts...)
}

func parseModelInt(primary, fallback string) int {
	if primary != "" {
		if v, err := strconv.Atoi(primary); err == nil {
			return v
		}
	}
	if fallback != "" {
		if v, err := strconv.Atoi(fallback); err == nil {
			return v
		}
	}
	return -1
}

func parseModelFloat(primary, fallback string) float64 {
	if primary != "" {
		if v, err := strconv.ParseFloat(primary, 64); err == nil {
			return v
		}
	}
	if fallback != "" {
		if v, err := strconv.ParseFloat(fallback, 64); err == nil {
			return v
		}
	}
	return -1
}
