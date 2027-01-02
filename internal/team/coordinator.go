package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kjelly/hufu/internal/semantic"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/audit"
	"github.com/kjelly/hufu/internal/config"
	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/decisionrt/catalog"
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/mcp"
	"github.com/kjelly/hufu/internal/media"
	"github.com/kjelly/hufu/internal/ollamaweb"
	"github.com/kjelly/hufu/internal/sidecar"
	"github.com/kjelly/hufu/internal/skill"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
	"go.yaml.in/yaml/v3"
)

// CoordTodoID is the special TodoItem ID used for the coordinator/orchestrator
// pseudo-task that appears in the TUI and status reporting.
const CoordTodoID = "__coord__"

var taskStatusRe = regexp.MustCompile(`\*\*Status:\*\*\s*(\S+)`)
var extraWSSeq atomic.Uint64
var actionWorkspaceSeq atomic.Uint64

// todoIDKey is a context key used to pass the current task's TodoItem ID
// down through executeTask → runAgentWithStatusAndHistory so that emitted
// StatusEvents can be attributed to a specific task for the TUI.
type todoIDKey struct{}

// modelKey is a context key used to pass the resolved model name down
// through executeTask → runAgentWithStatusAndHistory so that tool_result
// events can include the model for TUI display.
type modelKey struct{}

// llmUsageReceiptExpectedKey marks streams whose cumulative usage will be
// accounted by a worker/direct-agent execution receipt. Auxiliary streams
// (coordinator, sub-agent, repair, and plan-reviewer calls) have no such
// receipt and must feed the no-progress token counter directly.
type llmUsageReceiptExpectedKey struct{}

// taskTranscriptKey carries an optional runner-owned transcript recorder into
// the streaming callbacks for a verbatim task.
type taskTranscriptKey struct{}

// executionAttemptKey binds tool-call receipts and submit_result claims to the
// exact task attempt that produced them.
type executionAttemptKey struct{}

// leafExecutionKey marks an isolated model-fanout worker. A leaf may execute
// worker tools and emit receipts, but it must not form a decision or own the
// parent Todo lifecycle.
type leafExecutionKey struct{}

// taskRequiresResultKey carries task.Execution.RequiresResult down through
// executeTask → runAgentWithStatusAndHistory. That layer knows only the
// agent/prompt/history, not the task's own contract, but the same-turn stall
// nudge must fire only for tasks whose protocol actually needs submit_result
// -- a read-only worker that legitimately answers in plain text after one
// inspection is a normal completion, not a stall, and must never be nudged.
type taskRequiresResultKey struct{}

// delegationChainKey carries the "/"-joined chain of agent names that led to
// the current request_agent call, propagated through the context (the same
// way todoIDKey is) since the coordinator's mutable snapshot only ever holds
// the single currently-running agent's flat name.
type delegationChainKey struct{}

type TaskDef struct {
	EvidenceInventory        *EvidenceInventorySpec     `json:"-" yaml:"evidence-inventory,omitempty"`
	EvidenceInventoryBinding *EvidenceInventoryBinding  `json:"-" yaml:"-"`
	MediaBinding             *MediaTaskBinding          `json:"-" yaml:"-"`
	MediaInputDigest         string                     `json:"-" yaml:"-"`
	ImageInputs              []media.ImageInputSelector `json:"image_inputs,omitempty" yaml:"-"`
	ID                       string                     `json:"id,omitempty"`
	// WhenGoalContains is retained only so legacy manifests fail with a focused
	// validation finding. Runtime contract selection never reads goal prose.
	WhenGoalContains string `json:"-" yaml:"when-goal-contains,omitempty"`
	// InvariantVerification is repository-authored completion policy. Keeping it
	// out of JSON prevents a coordinator from granting report/gate authority.
	InvariantVerification InvariantVerificationMode `json:"-" yaml:"invariant-verification,omitempty"`
	// Phase is configuration-only when a runtime workflow is enabled. The
	// coordinator cannot set it through the agent tool; static task contracts
	// bind it to a runtime-owned workflow phase.
	Phase Phase `json:"-" yaml:"phase,omitempty"`
	// Action comes from a static contract or is compiled from the action
	// catalog (docs/reference/action-providers.md). Its JSON omission prevents a
	// coordinator from choosing a provider, action type, or payload at runtime.
	Action              *Action              `json:"-" yaml:"action,omitempty"`
	ActionInputBindings []ActionInputBinding `json:"-" yaml:"-"`
	// CatalogAction is set only by the runtime when it compiles a coordinator
	// catalog_action request; see docs/reference/action-providers.md.
	CatalogAction *CatalogActionBinding `json:"-" yaml:"-"`
	// CatalogInvocation is a decoded catalog_action request awaiting
	// compilation; it is never persisted.
	CatalogInvocation *CatalogInvocation `json:"-" yaml:"-"`
	// The following action-binding fields are runtime-owned occurrence
	// identity. They are populated from a frozen RunInputSnapshot and omitted
	// from coordinator/config decoding.
	RunInputSnapshotID            string            `json:"-" yaml:"-"`
	RunInputSnapshotHash          string            `json:"-" yaml:"-"`
	MaterializedActionPayloadHash string            `json:"-" yaml:"-"`
	BoundInputs                   map[string]string `json:"-" yaml:"-"`
	ContractID                    string            `json:"contract_id,omitempty"`
	ContractHash                  string            `json:"contract_hash,omitempty"`
	ContractRevision              int               `json:"contract_revision,omitempty"`
	Agent                         string            `json:"agent"`
	Goal                          string            `json:"goal"`
	Constraints                   string            `json:"constraints,omitempty"`
	Model                         string            `json:"model,omitempty"`
	ModelTopology                 []string          `json:"model_topology,omitempty"`
	// ResolvedExecutionTarget is trusted runtime-owned state. It is never
	// exposed through coordinator task JSON and is frozen into TodoItem at
	// admission alongside the legacy model/provider fields during migration.
	ResolvedExecutionTarget execution.ExecutionTarget   `json:"-" yaml:"-"`
	ExecutionTopology       []execution.ExecutionTarget `json:"-" yaml:"-"`
	// ResultContractSpec is authored only on a static team.yaml contract
	// task. It is configuration-only (never coordinator JSON) and overrides
	// the agent's default result contract for that contract ID.
	ResultContractSpec *agent.ResultContractSpec `json:"-" yaml:"result-contract,omitempty"`
	// ResultContract is the compiled contract identity bound at admission.
	// It is runtime-owned and frozen into the TodoItem.
	ResultContract       *ResultContractRef        `json:"-" yaml:"-"`
	DependencyResultView *DependencyResultViewSpec `json:"-" yaml:"dependency-result-view,omitempty"`
	// ExecutionRoute is the execution route frozen at admission for a
	// route-bound worker. It is runtime-owned and never coordinator JSON.
	ExecutionRoute *ExecutionRouteBinding `json:"-" yaml:"-"`
	// WorkerWorkspace is the worker-workspace policy frozen at admission.
	// It is runtime-owned and never coordinator JSON.
	WorkerWorkspace *WorkerWorkspacePolicy `json:"-" yaml:"-"`
	// WorkItem is the optional logical work-item ownership binding frozen at
	// admission. Nil preserves legacy behavior, replay, and policy hashes.
	WorkItem *WorkItemBinding `json:"-" yaml:"-"`
	// executionModelOverride is set only by the bounded non-durable
	// extra-model leaf path. It is intentionally not serialized or accepted
	// from coordinator/task input; the leaf receives an explicit single-model
	// agent/session and must not re-resolve the parent occurrence.
	executionModelOverride string
	// worksetModel is selected by an authored model binding during expansion.
	// Admission freezes it as the child's ordinary execution target.
	worksetModel string
	Sidecar      bool `json:"sidecar,omitempty"`
	Summarize    bool `json:"summarize,omitempty"`
	// OutputMode controls how the worker's output is returned to the
	// coordinator. "verbatim" captures tool activity in a runner-owned
	// transcript artifact and returns only its manifest, keeping raw output out
	// of later LLM context. Empty and "summary" preserve legacy behavior.
	OutputMode   string   `json:"output_mode,omitempty" yaml:"output-mode,omitempty"`
	ContextFiles []string `json:"context_files,omitempty"`
	PlanFirst    bool     `json:"plan_first,omitzero"`
	PlanID       string   `json:"plan_id,omitempty"`
	DependsOn    []int    `json:"depends_on,omitempty" yaml:"depends-on,omitempty"` // 0-based indices into the tasks array for this call
	// Named static edges are configuration-only. Contract compilation resolves
	// them against the current batch; durable occurrences retain resolved IDs.
	DependsOnContracts []string `json:"-" yaml:"depends-on-contracts,omitempty"`
	OnFailureContract  string   `json:"-" yaml:"on-failure-contract,omitempty"`
	// OrderAfter holds runtime-added ordering edges (0-based indices). A task
	// waits until each of these tasks has finished, whatever its outcome, but a
	// failure never blocks it. Resource serialization fills it for mutations
	// whose claims conflict; it is never read from model input.
	OrderAfter []int `json:"-" yaml:"-"`
	// Pipeline is shorthand for depends_on:[i-1]: the task waits for the
	// immediately preceding task in the same batch. Ignored on the first task.
	Pipeline bool `json:"pipeline,omitempty"`
	// Verify is an optional shell command that objectively checks the task's
	// deliverable (e.g. "test -f report.pdf", "go build ./..."). It runs after
	// the agent reports success but before the task is marked done; a non-zero
	// exit makes the task fail and triggers a retry. This guards against agents
	// that claim completion without producing the expected artifact.
	Verify     string            `json:"verify,omitempty" yaml:"verify,omitempty"`
	VerifyMode string            `json:"verify_mode,omitempty" yaml:"verify-mode,omitempty"`
	VerifySpec *VerificationSpec `json:"verify_spec,omitempty" yaml:"verify-spec,omitempty"`
	Requires   []string          `json:"requires,omitempty"`
	MaxRetries int               `json:"max_retries,omitempty" yaml:"max_retries,omitempty"` // Maximum number of retries if verify fails
	OnFailure  *int              `json:"on_failure,omitempty"`                               // 0-based index of the task to jump back to if verify fails
	// OnFailureClasses restricts which TaskFailureClass values may trigger
	// this task's on_failure back-edge. Configuration-only (never
	// coordinator-settable, like Action/Phase above) so an LLM coordinator
	// cannot bypass reliability policy by omitting or widening it. Nil/empty
	// preserves legacy behavior: any terminal failure triggers on_failure.
	//
	// Refs: docs/architecture/execution-runtime.md
	OnFailureClasses []TaskFailureClass `json:"-" yaml:"on-failure-classes,omitempty"`
	// Escalate makes each retry after a failure re-run the task on the next
	// stronger model in the model-list (ordered weakest→strongest).
	Escalate bool `json:"escalate,omitempty"`
	// AdversarialVerify is the number of skeptic LLM verifiers (0 = disabled,
	// capped at maxSkeptics) that independently try to refute the result after
	// the task succeeds; a majority refutation fails the task into the retry
	// path with the refutation as feedback.
	AdversarialVerify int `json:"adversarial_verify,omitempty"`
	// SideEffect classifies the task's side-effect risk (none, browser_interaction, workspace_write, external_write, infra_mutation, credential_mutation).
	SideEffect SideEffectClass `json:"side_effect,omitempty" yaml:"side_effect,omitempty"`
	// Recovery controls interrupted task recovery behavior (retry, reconcile, manual, never).
	Recovery RecoveryPolicy `json:"recovery,omitempty" yaml:"recovery,omitempty"`
	// ReconcileTool specifies an optional read-only probe command to verify state during crash recovery.
	ReconcileTool string `json:"reconcile_tool,omitempty"`
	// ToolRecovery declares the per-tool recovery contract the commit gate
	// reads for the exact tool a worker invokes. It is configuration-only for
	// the same reason DecisionProfile is: a coordinator that could declare
	// "this tool has a compensating operation" would satisfy require-rollback
	// by assertion, and the gate would check nothing (spec §30.1).
	ToolRecovery map[string]ToolRecoverySpec `json:"-" yaml:"tool-recovery,omitempty"`
	// Execution encapsulates execution contract semantics (kind, requires_result, requires_verification, allows_replay).
	Execution           ExecutionContract `json:"execution,omitempty" yaml:"execution,omitempty"`
	Kind                TaskKind          `json:"kind,omitempty" yaml:"kind,omitempty"`
	Advances            []string          `json:"advances,omitempty" yaml:"advances,omitempty"`
	ExpectedStateChange string            `json:"expected_state_change,omitempty" yaml:"expected_state_change,omitempty"`
	// Optional contracts are authorized for the active workflow phase but do
	// not have to be dispatched for that phase to advance.
	Optional           bool                `json:"optional,omitempty" yaml:"optional,omitempty"`
	RecoveryHypothesis *RecoveryHypothesis `json:"recovery_hypothesis,omitempty" yaml:"recovery_hypothesis,omitempty"`
	ResourceClaims     []string            `json:"resource_claims,omitempty" yaml:"resource_claims,omitempty"`
	Resources          []ResourceClaim     `json:"resources,omitempty" yaml:"resources,omitempty"`
	// FactRefs substitutes {name} in this task's Goal and Constraints with a
	// named fact, artifact, or receipt-verified runtime output from an EARLIER
	// task, resolved by the runtime before dispatch. This exists so
	// a coordinator never retypes a value another task already discovered
	// (a list, a computed count, a resolved path) into a later task's prose.
	FactRefs []FactRef `json:"fact_refs,omitempty" yaml:"fact_refs,omitempty"`
	// EvidenceFrom names completed tasks of this run whose typed results
	// this task needs as evidence, such as the review whose finding a critic
	// checks. The worker receives their results and may read the workset
	// inputs each was given. Unlike the batch-relative depends_on it can name
	// a task from an earlier batch, and it never orders scheduling.
	EvidenceFrom   []string                 `json:"evidence_from,omitempty" yaml:"-"`
	WorksetBinding *WorksetBinding          `json:"workset_binding,omitempty"`
	WorksetReceipt *WorksetExpansionReceipt `json:"workset_receipt,omitempty"`
	// FanOut, when set, replaces this single submitted task with one task per
	// workset item entirely inside the runtime. Artifact-backed manifests are
	// the supported contract. Source is the deprecated path-based TSV
	// compatibility input and is retained for one release cycle; Goal is
	// ignored and GoalTemplate's scalar placeholders are substituted by Hufu.
	// This exists so a coordinator never has to retype data-derived literals
	// into many near-identical dispatches. See expandFanOutTasks.
	FanOut *FanOutSpec `json:"fan_out,omitempty" yaml:"fan_out,omitempty"`
	// DecisionProfile selects the decision rigor profile for this task. It is
	// configuration-only: the `json:"-"` tag keeps it out of the coordinator's
	// task payload so an LLM can never lower configured rigor, exactly as
	// Phase and Action are protected
	// (docs/architecture/decision-runtime.md §9).
	DecisionProfile string `json:"-" yaml:"decision-profile,omitempty"`
	// DecisionOptions are the alternatives a decision task weighs. They are
	// configuration-only for the same reason DecisionProfile is: if the model
	// under scrutiny also chose what counts as an alternative, the no-go gate
	// would check nothing (spec §19).
	DecisionOptions []DecisionOption `json:"-" yaml:"decision-options,omitempty"`
	// DecisionAssumptions are the typed assumptions the decision rests on.
	DecisionAssumptions []DecisionAssumption `json:"-" yaml:"decision-assumptions,omitempty"`
	// DecisionFacts are static, configuration-owned facts supplied to the
	// sealed decision packet. They are deliberately absent from model task
	// JSON so a coordinator cannot inject or replace decision evidence.
	DecisionFacts map[string]any `json:"-" yaml:"decision-facts,omitempty"`
	// DecisionArtifacts are static artifact evidence declarations. The runtime
	// resolves each opaque reference through the workspace artifact store
	// before any judge is dispatched.
	DecisionArtifacts []ArtifactRef `json:"-" yaml:"decision-artifacts,omitempty"`
	// DecisionBaseRates are static outside-view declarations. Their sources are
	// resolved and integrity-checked by the decision engine before JUDGE.
	DecisionBaseRates []BaseRateEvidence `json:"-" yaml:"decision-base-rates,omitempty"`
	// DecisionProvenance records advisory source lineage for independence
	// reporting. Parent declarations are never trusted for grouping.
	DecisionProvenance []EvidenceProvenance `json:"-" yaml:"decision-provenance,omitempty"`
	// SubagentProvider is configuration-owned. The coordinator model cannot
	// choose or lower it at dispatch time, exactly as DecisionProfile, Action
	// and Phase are protected
	// (docs/architecture/execution-runtime.md).
	SubagentProvider string `json:"-" yaml:"subagent-provider,omitempty"`
}

// FactRef names one substitution: {Name} in the consuming task's Goal and
// Constraints is replaced with either the named Fact (task_result.Facts[Fact]
// from the task TaskID already submitted, JSON-encoded unless it is already a
// plain string) or the named Artifact (matched by exact Description against
// that task's own submit_result artifacts, resolved to its Path). RuntimeOutput
// selects a canonical runtime value checked against the current run's receipt
// and frozen input snapshot. Exactly one selector must be set.
type FactRef struct {
	Name          string `json:"name" yaml:"name"`
	TaskID        string `json:"task_id" yaml:"task_id"`
	Fact          string `json:"fact,omitempty" yaml:"fact,omitempty"`
	Artifact      string `json:"artifact,omitempty" yaml:"artifact,omitempty"`
	RuntimeOutput string `json:"runtime_output,omitempty" yaml:"runtime_output,omitempty"`
}

// FanOutSpec names an artifact-backed workset source and a goal template.
// Source is retained as a deprecated relative TSV compatibility path; new
// contracts should use SourceArtifact so source identity and digest survive
// retry/resume. GoalTemplate placeholders must match bounded workset
// bindings, checked before any child is expanded.
type FanOutSpec struct {
	Source         string  `json:"source" yaml:"source,omitempty"`
	SourceArtifact FactRef `json:"source_artifact,omitempty" yaml:"source-artifact,omitempty"`
	GoalTemplate   string  `json:"goal_template" yaml:"goal-template"`
	ModelBinding   string  `json:"model_binding,omitempty" yaml:"model-binding,omitempty"`
	// BindSourceEvidence makes the runtime set every child's evidence_from to
	// the source artifact's producing task and reject a model-supplied list.
	BindSourceEvidence bool `json:"bind_source_evidence,omitempty" yaml:"bind-source-evidence,omitempty"`
}

// ResourceClaimMode describes how a task uses a shared resource.
type ResourceClaimMode string

const (
	ResourceRead      ResourceClaimMode = "read"
	ResourceWrite     ResourceClaimMode = "write"
	ResourceExclusive ResourceClaimMode = "exclusive"
)

// ResourceClaim is a scheduler-level lock declaration. Legacy
// TaskDef.ResourceClaims entries are treated as exclusive claims.
type ResourceClaim struct {
	Resource string            `json:"resource" yaml:"resource"`
	Mode     ResourceClaimMode `json:"mode" yaml:"mode"`
}

// UnmarshalJSON handles legacy "task" field by mapping it to Goal, and legacy "strict_result" / "strict-result" fields.
func (t *TaskDef) UnmarshalJSON(data []byte) error {
	type Alias TaskDef
	aux := &struct {
		Task             *string `json:"task"`
		StrictResult     *bool   `json:"strict_result"`
		StrictResultDash *bool   `json:"strict-result"`
		*Alias
	}{Alias: (*Alias)(t)}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if t.Goal == "" && aux.Task != nil {
		t.Goal = *aux.Task
	}
	if (aux.StrictResult != nil && *aux.StrictResult) || (aux.StrictResultDash != nil && *aux.StrictResultDash) {
		t.Execution.RequiresResult = true
	}
	return nil
}

// UnmarshalYAML handles legacy "task" field by mapping it to Goal, and legacy "strict-result" / "strict_result" fields.
func (t *TaskDef) UnmarshalYAML(node *yaml.Node) error {
	type Alias TaskDef
	var aux struct {
		Task              *string `yaml:"task"`
		StrictResult      *bool   `yaml:"strict-result"`
		StrictResultUnder *bool   `yaml:"strict_result"`
		*Alias            `yaml:",inline"`
	}
	aux.Alias = (*Alias)(t)
	if err := node.Decode(&aux); err != nil {
		return err
	}
	if t.Goal == "" && aux.Task != nil {
		t.Goal = *aux.Task
	}
	if (aux.StrictResult != nil && *aux.StrictResult) || (aux.StrictResultUnder != nil && *aux.StrictResultUnder) {
		t.Execution.RequiresResult = true
	}
	return nil
}

type DirectAgentResult struct {
	AgentName string
	Output    string
	Error     error
	// ReplanRequired marks a first-threshold no-progress result. The fast path
	// must escalate to the coordinator instead of retrying the direct worker,
	// since each direct attempt starts a fresh run-scoped budget.
	ReplanRequired bool
	// Steps is the number of LLM/tool steps the direct agent executed.
	// Used by the fast-path router to drive auto-escalation decisions.
	Steps int
}

type agentResult struct {
	model  string
	output string
	err    error
}

const maxConcurrentModels = 3

// maxDraftsPerSession caps the number of skill draft candidates that
// checkSkillPatterns will surface per session. It is the last line of
// defense after upstream frequency, semantic, and prefix filters; even
// if all upstream filters let too many through, the user sees at most
// this many drafts in a session.
const maxDraftsPerSession = 3

// summaryMaxRunes is the character cap for the short task summary that
// the TODO panel shows alongside each task. The full output is kept in
// the task's Output field; only the summary is truncated to this size.
const summaryMaxRunes = 300

// coordToolBase provides the common ProviderOptions implementation for all
// coordinator tools, eliminating the repeated pOpts field + ProviderOptions()
// + SetProviderOptions() boilerplate in each tool type.
type coordToolBase struct {
	opts fantasy.ProviderOptions
}

func (b *coordToolBase) ProviderOptions() fantasy.ProviderOptions        { return b.opts }
func (b *coordToolBase) SetProviderOptions(opts fantasy.ProviderOptions) { b.opts = opts }

// providerSemaphoreState is shared by a coordinator and its isolated
// extra-model clones. ProviderManager resolves the effective provider policy;
// this state owns the Coordinator-side semaphore lifecycle.
type providerSemaphoreState struct {
	mu  sync.Mutex
	sem map[string]chan struct{}
}

// backendSemaphoreState owns worker-attempt concurrency buckets. Unlike the
// provider semaphore, its keys are immutable execution backend identities and
// therefore include external agent runtimes such as Codex.
type backendSemaphoreState struct {
	mu  sync.Mutex
	sem map[string]chan struct{}
}

type Coordinator struct {
	runInputInvocationDir string
	mediaAdmissionGate    chan struct{}
	// recoveryBranch selects a read-only source without checking it out.
	recoveryBranch       string
	historicalTaskReader HistoricalTaskReader

	mu                    sync.RWMutex
	observationCaptureMu  sync.Mutex
	closeOnce             sync.Once
	closeErr              error
	session               *TeamSession
	providerManager       *agent.ProviderManager
	mcpManager            *mcp.MCPToolManager
	coreTools             []fantasy.AgentTool
	decisionPrimitives    *catalog.Service
	decisionPrimitiveGate chan struct{}
	controlDecisions      *control.Service
	decisionSidecars      *decisionSidecarResolver
	agentCache            map[string]fantasy.Agent
	agentToolNameCache    map[string][]string
	agentCacheMu          sync.RWMutex
	round                 int
	baseRounds            int // rounds completed before the last round-state reset (resume/continue)
	verbose               bool
	think                 bool
	reportStatus          StatusReporter
	sessionData           *SessionData
	// sessionMu guards all reads and writes of sessionData. Parallel task
	// goroutines (dag_scheduler -> executeTask) concurrently mutate the shared
	// sessionData through persistContextManifest and saveCheckpoint; without
	// this lock their read-modify-write plus json.Marshal in SaveSession races.
	// It is distinct from c.mu: c.mu also guards sub-service pointers and is
	// reentered via SessionStore(), so it cannot be held across SaveSession.
	sessionMu sync.RWMutex
	// branchStateMu serializes updateBranchState's session-tree
	// load-modify-save. branchStateFingerprint identifies the branch state
	// last written, so a checkpoint that changes nothing it records skips the
	// rewrite.
	branchStateMu          sync.Mutex
	branchStateFingerprint string
	taskTracker            *TaskTracker
	// restoredTodoIDs identifies task occurrences loaded from a persisted
	// session/event projection. It is intentionally independent of the current
	// journal attachment: a restored task keeps its canonical execution model
	// even when the journal is unavailable during resume.
	restoredTodoIDs   map[string]struct{}
	restoredTodoIDsMu sync.RWMutex
	// admittedTodoIDs identifies current-run task occurrences after their
	// creation boundary commits. They share the same frozen model authority as
	// restored occurrences, while remaining distinguishable so the initial
	// non-durable extra-model fanout can still run once.
	admittedTodoIDs                    map[string]struct{}
	admittedTodoIDsMu                  sync.RWMutex
	skills                             []*skill.SkillDef
	conversationHistory                []fantasy.Message
	conversationHistorySourceCounts    []int
	conversationHistorySourceRanges    [][]CompactionRange
	conversationHistoryMu              sync.Mutex
	conversationHistorySourceOffset    int
	conversationHistoryNextSourceIndex int
	lastCompactionSummary              *StructuredSummary
	// compactionState is the validated durable conversation owner. The legacy
	// history files and SessionTree branch summary are projections only.
	compactionMu                      sync.Mutex
	compactionState                   *ConversationCompactionState
	compactionBranchID                string
	compactionRecoveryErr             error
	initialPrompt                     string
	requestAcceptanceModel            RequestAcceptanceModel
	requestContractMu                 sync.Mutex
	requestContract                   *RequestContractEnvelope
	requestContractRef                string
	requestContractArtifact           ArtifactRef
	requestContractRevision           uint64
	requestContractInput              string
	coordinatorProtocolRepairsAttempt atomic.Int32
	coordinatorProtocolRepairsSuccess atomic.Int32
	repairBudget                      coordinatorRepairBudget
	coordinatorPolicyRepairsAttempt   atomic.Int32
	coordinatorPolicyRepairsSuccess   atomic.Int32
	coordinatorPolicyRepairPending    atomic.Bool
	// coordinatorToolErrorStreak counts consecutive coordinator tool error
	// responses; see maxConsecutiveCoordinatorToolErrors.
	coordinatorToolErrorStreak       atomic.Int32
	coordinatorPolicyRepairExhausted atomic.Bool
	// coordinatorCallsAfterWorkflowFailure counts coordinator tool calls made
	// while the phase workflow is FAILED; see
	// maxCoordinatorCallsAfterWorkflowFailure.
	coordinatorCallsAfterWorkflowFailure atomic.Int32
	contextRequestSeq                    atomic.Uint64
	// executionAttemptSeq identifies coordinator model-stream invocations
	// within one public execution run. It is deliberately separate from task
	// retry attempts and from context-request telemetry sequencing.
	executionAttemptSeq    atomic.Uint64
	initialToolCorrections atomic.Int32
	// staticToolNarrowingReported keeps the static tool-grant narrowing
	// status line to once per event key in this process.
	staticToolNarrowingReported sync.Map
	projectDir                  string
	allowedPaths                []string
	// artifactStoreRoot is the coordinator-owned CAS root. Isolated
	// extra-model coordinators change session.Workspace, but must continue to
	// resolve the parent run's immutable artifact capabilities from this root.
	artifactStoreRoot string
	// loadedRequiredResourcesMu guards loadedRequiredResources, the in-memory
	// content ValidateRequiredResourceLocks resolved for this run
	// (resource_lock_replay.go). PR-3's bind/inject step is the first real
	// consumer; nothing reads it yet.
	loadedRequiredResourcesMu sync.Mutex
	loadedRequiredResources   []*LoadedResource
	// Context budget reporting (§5.4). Populated by buildSystemPrompt so the
	// execution report can emit a token-usage breakdown without re-deriving the
	// assembled prompt.
	ctxReportMu        sync.RWMutex
	lastCtxBreakdown   ContextUsageBreakdown
	lastCtxBudget      ContextBudget
	lastCtxModel       string
	lastCtxReportReady bool
	wrapUp             atomic.Int32
	// blockedWrapUpTasks is guarded by wrapUpMu. A task-derived stop can be
	// released after its exact occurrences recover, without clearing an
	// operator, budget, or workflow stop stored as wrapUp=1.
	blockedWrapUpTasks         map[string]struct{}
	initialDelegationAttempted atomic.Bool
	finishCalled               atomic.Bool // set when the finish tool completes; cleared per orchestrator run
	continuationInterrupted    atomic.Bool // set when a continuation stops before a workflow can safely finish
	invocationFailureFinalized atomic.Bool // idempotence guard for public admission failures
	// freshSession requests an event-store root branch on the next run. It is
	// set by CLI --new so archived events remain auditable without being
	// replayed into the new session's task projection.
	freshSession atomic.Bool
	// sessionResume restores only an explicitly selected canonical session.
	sessionResume atomic.Bool
	// Original run of the selected canonical request, checked again after admission.
	restoreOperationFamily string
	// freshSessionMemory prevents a --new invocation from injecting a prior
	// session's archive into its new coordinator or worker prompts. Unlike
	// freshSession, it remains set for this coordinator's whole lifetime.
	freshSessionMemory           atomic.Bool
	current                      atomic.Pointer[currentSnapshot]
	currentStageStart            time.Time
	currentStageStartMu          sync.RWMutex
	auditLogger                  *audit.AuditLogger
	ownsAuditLogger              bool
	auditLoggerCloseOnce         sync.Once
	auditLoggerCloseErr          error
	sshSessionMgr                *tools.SSHSessionManager
	restrictedSSH                *sshpolicy.Runtime
	sshApprovedScope             sshpolicy.ApprovedScope
	sshSnapshotMu                sync.Mutex
	sshTaskSnapshots             map[string]*sshpolicy.PolicySnapshot
	sshBindings                  *restrictedSSHBindingCache
	terminalSessionMgr           *TerminalSessionManager
	terminalBroker               *TerminalBroker
	terminalControlMu            sync.Mutex
	terminalPauses               map[string]*terminalTaskPause
	terminalRoundCancels         map[string]context.CancelFunc
	terminalRoundDone            map[string]chan struct{}
	terminalRoundShutdownTimeout time.Duration
	ptyTerminalEnabled           bool
	// Silent-stall watchdog (coordinator_stall_watchdog.go): detects periods
	// with no forward-progress signal at all, distinct from a single slow
	// tool call, and leaves a goroutine dump as evidence.
	stallThreshold              time.Duration
	stallMaxDumps               int32
	stallPollInterval           time.Duration
	invocationWatchdog          atomic.Pointer[invocationWatchdog]
	invocationLeaseMu           sync.Mutex
	invocationLeaseHeld         bool
	invocationLeaseWait         chan struct{}
	invocationLease             *invocationLease
	providerBoundaryMu          sync.Mutex
	providerBoundaryLifecycleMu sync.Mutex
	providerBoundaryStarted     bool
	providerBoundaryErr         error
	preflightMu                 sync.Mutex
	preflightContext            context.Context
	preflightOwner              *invocationOwner
	preflightLease              *invocationLease
	preflightStarting           bool
	// providerBoundaryStart is a deterministic test seam for startup-admission
	// tests. Production always uses ProviderManager.StartInvocationProxy.
	providerBoundaryStart func(context.Context, string) error
	providerBoundaryAbort func() error
	skillUsage            map[string]*skillUsageState
	skillUsageMu          sync.Mutex
	// resultValidationFailures counts structured payloads rejected since each
	// Todo's previous receipt.
	resultValidationMu          sync.Mutex
	resultValidationFailures    map[string]int
	delegatedTasks              map[string]int
	evidenceInventoryDispatchMu sync.Mutex
	parsedPlanDispatchMu        sync.Mutex
	delegatedTasksMu            sync.Mutex
	taskCache                   TaskCache
	evidenceService             EvidenceService
	cachePolicy                 CachePolicy
	cachePolicyMu               sync.RWMutex
	executionProfile            ExecutionProfile
	// blockedThisRound holds tasks whose worker reported them blocked during
	// this invocation. Guarded by delegatedTasksMu and reset with it, so a
	// later user message can lift a block by dispatching the step again.
	blockedThisRound map[string]bool
	// decisionBlocks holds worker attempts stopped by a block-on decision;
	// see decision_primitive_block.go.
	decisionBlocks   map[decisionBlockKey]string
	decisionBlocksMu sync.Mutex
	// modelExecutionID is set only on an isolated extra-model coordinator.
	// It disambiguates receipts/manifests that share a Todo attempt.
	modelExecutionID           string
	modelFanout                *modelFanoutBinding
	memoryOutcomeMu            sync.Mutex
	executionProfileMu         sync.RWMutex
	goalMode                   GoalMode
	goalModeMu                 sync.RWMutex
	capabilityCache            map[string]CapabilityResult
	capabilityCacheMu          sync.Mutex
	capabilityInflight         map[string]chan CapabilityResult
	journal                    *taskJournal // persistent task-result journal (nil when disabled)
	taskProjectionMu           sync.Mutex   // serializes lifecycle snapshots and action observations
	noJournal                  bool
	eventStore                 *EventStore // append-only session event store
	collectionOriginValidation *collectionOriginValidation
	recoveryProjectionCache    recoveryProjectionCache
	experienceLineage          experienceLineageCache
	recoveryChanges            recoveryChangeLog
	strategyChanges            strategyChangeLog
	emittedTaskTransitions     map[string]bool // all durable event idempotency keys; legacy name retained for compatibility
	eventOnceMu                sync.Mutex
	decisionJournalMu          sync.Mutex
	decisionObservationMu      sync.Mutex // serializes bound-context read admission and publication
	scopedDecisionJournal      EventJournal
	// decisionControlPlane is pinned by the parent coordinator before an
	// isolated extra-model leaf starts. It keeps decision artifacts, the
	// cross-run index, and the branch-scoped journal in the parent control
	// workspace even though the leaf owns a separate worker workspace.
	decisionControlPlaneMu  sync.Mutex
	decisionControlPlane    *decisionControlPlane
	decisionStore           ArtifactStore
	beliefMu                sync.Mutex
	beliefRuntime           *coordinatorBeliefs
	decisionIndexProjection *DecisionIndex
	dualWriteFailures       atomic.Int64
	contextRepo             contextstore.Repository // canonical context store used by prompt assembly and maintenance
	ownsContextRepo         bool
	contextRepoCloseOnce    sync.Once
	contextRepoCloseErr     error
	memoryRankingPolicy     MemoryRuntimeRankingPolicy
	workerMemorySvc         WorkerMemoryService // WP-3 per-worker memory recall service.
	// semanticRuntime is the optional Ollama semantic lane (nil when the
	// effective semantic-retrieval mode is off). Clones share it; only the
	// constructing coordinator closes it.
	semanticRuntime     *SemanticRetrievalRuntime
	ownsSemanticRuntime bool
	semanticSettings    semantic.Settings
	semanticTraceHasher contextstore.TraceHasher
	semanticTraceSink   func(contextstore.SemanticRetrievalTrace)
	// lastSemanticRun is the semantic retrieval report of the latest finished
	// run, captured before the run identity is cleared.
	lastSemanticRunMu                sync.Mutex
	lastSemanticRun                  *SemanticRetrievalReportData
	sharedMemorySvc                  SharedMemoryService // canonical shared persistent memory service.
	asyncTasksWg                     sync.WaitGroup      // tracks in-flight async candidate writes before run finalization
	skillsMu                         sync.RWMutex
	modelList                        []config.ModelEntry
	modelProfileRuntime              *ModelProfileRuntime
	sidecarModel                     string
	semanticRunInputResolverOverride SemanticRunInputResolver
	// runInputResolutionFailures maps an input whose semantic translation
	// failed, so the team default applied, to the redacted reason. Guarded
	// by mu; reset for each invocation's input resolution.
	runInputResolutionFailures map[string]string
	sidecarInst                *sidecar.Sidecar
	sidecarInitMu              sync.Mutex
	sidecarInit                bool
	guardModel                 string
	guardInst                  *sidecar.Sidecar
	guardInitMu                sync.Mutex
	guardInit                  bool
	judgeModel                 string
	judgeInst                  *sidecar.Sidecar
	judgeInitMu                sync.Mutex
	judgeInit                  bool
	planReviewerModel          string
	cachedWorkerContext        string
	workerCtxOnce              sync.Once
	autoLoadedSkills           []*skill.SkillDef
	autoLoadedSkillsMu         sync.RWMutex
	forcedSkillNames           map[string]bool // set of skill names specified via --skill
	maxConcurrent              int
	// executionPolicy is constructed once after all execution backends have
	// been registered. Its public snapshot is persisted at run admission; all
	// scheduler and backend semaphores consume this immutable state instead of
	// reading live team/provider configuration.
	executionPolicy *executionPolicyState
	// inputModelRoutes holds the operator's model-route input selections. They
	// come from explicit inputs at construction or from the frozen policy of
	// the resumed session, and are part of executionPolicy.
	inputModelRoutes []ExecutionInputModelRouteSnapshot
	// costManager is the root-owned economic ledger created from executionPolicy.
	// Extra-model coordinators share this pointer so reservations serialize
	// across the complete in-process run.
	costManager *CostManager
	// providerSemState holds a lazily-created concurrency-limiting channel per
	// canonical effective provider key, sized from ProviderManager's execution
	// policy. It is shared with isolated extra-model clones.
	providerSemStateMu   sync.Mutex
	providerSemState     *providerSemaphoreState
	providerQuotaMu      sync.Mutex
	providerQuotaLimiter *providerQuotaLimiter
	backendSemStateMu    sync.Mutex
	backendSemState      *backendSemaphoreState
	sessionTime        time.Time
	stmWriteMu         sync.Mutex // serializes Read-Modify-Write STM operations to prevent lost-updates
	ltmWriteMu         sync.Mutex // Protect LTM file reads and writes

	// Skill pattern detection
	skillDetector         *skill.SkillPatternDetector
	skillGenerator        *skill.AutoSkillGenerator
	skillPatternsDetected int // count of patterns detected in current session
	maxDrafts             int // per-session cap on skill draft candidates (0 disables)

	// stepConfirmFn must be set before Run() or protected by stepConfirmFnMu.
	stepConfirmFn       func(context.Context, []TaskDef) (bool, error)
	stepConfirmFnMu     sync.RWMutex
	hooks               *hooks.HookRegistry
	rbashMode           bool
	restrictedPath      string
	noNet               bool
	forceMCP            bool
	workerSummariesOnce sync.Once
	workerSummaries     map[string]string
	workerSummariesMu   sync.Mutex
	pendingPlans        map[string]*PlanEntry
	lastFailureMu       sync.RWMutex
	lastFailureAgent    string
	lastFailureTask     string
	lastFailureTodoID   string
	lastFailureDetail   string
	// approvedOutputs stores actual task output once autoApprovePlan executes.
	// CRITICAL: Always access under pendingPlansMu. All access points:
	//   - review() lines 246-248: read + delete under lock
	//   - autoApprovePlan() line 289: write under lock
	// Do NOT read or write without holding pendingPlansMu.
	approvedOutputs   map[string]string
	approvedErrors    map[string]error
	pendingPlansMu    sync.Mutex
	forcePlanFirst    bool
	autoSkillsEnabled bool

	sessionToolPermissions   map[string]bool // toolName -> allowed (permanent session decision)
	sessionToolPermissionsMu sync.RWMutex

	taskResults   map[string]*TaskResult
	taskResultsMu sync.RWMutex
	// occurrenceControllers are the sole owner of per-todo attempt identity,
	// result latching, reservation, and pending submission state. taskResults is
	// retained as a compatibility projection for trusted coordinator lookups and
	// older test fixtures; it is never consulted to authorize submit_result.
	occurrenceControllersMu sync.Mutex
	occurrenceControllers   map[string]*taskOccurrenceController
	stepReceipts            *ExecutionStepReceiptRegistry
	taskAttempts            map[string]int
	// actionProposals is the session's action catalog proposal index.
	actionProposals teamActionProposalIndex
	// teamActionRejections counts recoverable catalog dispatch rejections in
	// the current public invocation.
	teamActionRejections atomic.Int32
	taskAttemptsMu       sync.RWMutex
	toolPolicyVerdicts   map[string]string
	toolPolicyVerdictsMu sync.Mutex
	structuredStepRunner StructuredStepRunner

	// executionRunID is the run identity of the active top-level
	// Run/Continue invocation.
	executionEventsMu sync.RWMutex
	executionRunID    string
	// workflowCheckpointMu orders checkpoints' workflow_state_changed
	// appends with their session checkpoint writes; workflowEventFingerprint is the
	// last snapshot appended.
	workflowCheckpointMu     sync.Mutex
	workflowEventFingerprint string
	invocationIDMu           sync.RWMutex
	invocationID             string
	// executionRunHistory retains every run identity allocated by this
	// coordinator instance, including a run whose terminal projection later
	// fails. CLI callers snapshot the length before dispatch and publish the
	// newly allocated IDs so operators can inspect every attempted invocation.
	executionRunHistoryMu       sync.RWMutex
	executionRunHistory         []string
	workItemOwnershipMu sync.Mutex
	workItemOwnership   *workItemOwnershipRegistry

	wrapUpMu                    sync.Mutex
	workflowBudgetDrainReason   string
	parkedWorksetCollections    []submitResultRuntimeIdentity
	parkedWorksetCollectionsRun string
	runInputAssignments         []RunInputAssignment
	runInputSelectionRunID      string
	// executionCompatibilityObserver contains only a read-only, content-free
	// preflight summary. It is flushed after a public invocation has allocated
	// its durable run/branch identities; failures are telemetry gaps only.
	executionCompatibilityMu       sync.Mutex
	executionCompatibilityObserver *ExecutionCompatibilityObserver

	// lastCompletedRunDeprecatedReport snapshots the per-run deprecated
	// memory-usage aggregate just before beginExecutionRun's deferred close
	// clears the active event store / executionRunID. Without this, a
	// post-run --report call would always see an empty executionRunID and
	// the report would omit the just-completed run's counts (HF-MEM5-007:
	// per-run aggregate must remain observable after the run finishes).
	//
	// lastCompletedRunDeprecatedCaptured is the sentinel for "a completed
	// run was captured". Its presence is independent of whether the
	// captured aggregate has entries — a zero-use run captures an empty
	// slice, and that empty slice is the authoritative answer for that run.
	// Without this independent flag, DeprecatedMemoryToolReport would
	// treat an empty captured slice as "no run captured yet" and fall
	// through to disk rehydration, misreporting the just-finished run as
	// having inherited the prior run's compatibility counts.
	lastCompletedRunDeprecatedReport  []DeprecatedMemoryToolUsage
	lastCompletedRunDeprecatedCapture bool
	lastCompletedRunDeprecatedMu      sync.RWMutex

	// One-shot startup validation of configured model names.
	validateModelsOnce sync.Once
	validateModelsErr  error

	// Unattended / budget controls for no-human-watching operation.
	unattended  bool
	autoApprove bool
	// budgetLedger is the single owner of this run's resource counters
	// (spec §29, Phase 0.5). It is embedded so every existing reference keeps
	// resolving to the same storage; tokenBudgetRoot still decides which
	// coordinator's ledger is authoritative for a run.
	budgetLedger
	// disciplines holds the armed execution contract per task. An empty map is
	// the normal state: only tasks under a decision profile arm one, so both
	// discipline hooks are no-ops for every other task (spec §29-§32).
	disciplineMu sync.Mutex
	disciplines  map[string]*taskDiscipline
	// decisionProfileOverride is the run-scoped --decision-profile value, the
	// top layer of the precedence chain (spec §8).
	decisionProfileOverride       string
	tokenBudgetOwner              *Coordinator
	acceptanceCmd                 string // optional shell command run at finish
	acceptanceSpec                *AcceptanceSpec
	acceptanceContractFixed       bool
	acceptanceContractRevision    int
	continuationResume            *ContinuationCheckpoint
	metricsMu                     sync.RWMutex
	retriesByFailureClass         map[TaskFailureClass]int
	retrySuppressionsByReason     map[string]int
	retrySuppressionSeen          map[string]bool
	preflightFailuresCaught       int
	nonAssertingVerifiersRejected int
	antiThrashing                 AntiThrashingState
	compactions                   int
	contextWindowTelemetry        ContextWindowTelemetrySummary
	tokensSinceCriterionProgress  int64
	// turnsSinceCriterionProgress counts coordinator model turns
	// (runOrchestrator invocations) since the last objective criterion
	// advancement. Reset only by criterion progress (§8.1, WP-12).
	turnsSinceCriterionProgress int
	// tasksSinceCriterionProgress counts TodoItems added (AddBatch) since
	// the last objective criterion advancement. Reset only by criterion
	// progress (§8.1, WP-12).
	tasksSinceCriterionProgress int
	// noProgressReplanTripped records whether the first no-progress
	// threshold (replan_required) has already fired for the current
	// accumulation, so the second threshold (stop-and-partial) is only
	// reached after a fresh accumulation crosses again (§8.1, WP-12).
	noProgressReplanTripped   bool
	noProgressStopTripped     bool
	reliabilityUsageByAttempt map[string]int
	// noProgressUsageOwner routes accounting from an isolated extra-model
	// clone back to the coordinator that owns the active run budget.
	noProgressUsageOwner     *Coordinator
	noProgressUsageNamespace string
	rollbackCmd              string // optional shell command run on acceptance failure
	selfHealingAttempts      int
	// finishRejections counts the finish calls the runtime refused, with the
	// last reason and submitted report, for the terminal summary.
	finishRejectionMu sync.Mutex
	finishRejections  finishRejection
	// acceptanceRecovery permits the bounded repair turns requested after a
	// blocking acceptance failure.  A run may already be in wrap-up because a
	// round/budget circuit breaker fired; refusing every new delegation there
	// makes acceptance self-healing impossible.  The flag is cleared when the
	// run is reset or a finish succeeds.
	acceptanceRecovery atomic.Bool
	budgetTripped      atomic.Bool
	lastRunResult      *RunResult
	lastRunResultMu    sync.RWMutex
	// terminalLifecycleMu protects only the terminal state transition and
	// candidate pointer. It must never be held across event-store or session
	// disk I/O.
	terminalLifecycleMu           sync.Mutex
	terminalLifecycleRunID        string
	terminalLifecycleState        terminalLifecycleState
	terminalLifecycleCandidate    *RunResult
	terminalLifecycleSnapshot     *RunResult
	terminalReportSections        []RunReportSection
	terminalLifecycleDone         chan struct{}
	terminalLifecyclePrepareDone  chan struct{}
	terminalLifecyclePrepared     bool
	terminalLifecycleErr          error
	terminalLifecycleWaitTimedOut bool
	// decisionTerminal owns the decision-intent preparation phase that occurs
	// before terminalLifecycle elects its immutable candidate. Its mutex is
	// never held while a provider, artifact store, or event store is called.
	decisionTerminalMu       sync.Mutex
	decisionTerminal         decisionTerminalRuntime
	workspaceRecoveryMu      sync.Mutex
	pendingWorkspaceRecovery *workspaceProviderRecovery
	lastEvidenceManifest     *EvidenceManifest
	lastEvidenceManifestMu   sync.RWMutex
	diagnosticPackets        []DiagnosticPacket
	diagnosticPacketsMu      sync.RWMutex
	pendingDiagnosticPackets map[string]DiagnosticPacket
	planRevisions            []PlanRevision
	planRevisionsMu          sync.RWMutex
	planMaxTasks             int
	planMaxAttempts          int
	planReviews              map[string]PlanReviewResult
	planReviewsMu            sync.RWMutex
	// contractWarnings deduplicates contract_warning events per
	// (todoID, code, message) within a single dispatch cycle, so that both
	// the ExecuteTasks preflight and the executeTask execution-path check
	// (and the crash-resume path that bypasses ExecuteTasks) collectively
	// emit at most one warning per finding per task. This is a shared pointer
	// so cloned/isolated coordinators (extra-models) participate in the same
	// dedup set rather than each re-emitting the same warning.
	// contractWarningsOnce guards the lazy initialization of the pointer
	// because the scheduler dispatches ready tasks in goroutines and
	// extra-models spawns per-model clones concurrently; unsynchronized nil
	// checks would race and could lose the dedup set. Refs: §4.3, WP-02.
	contractWarnings     *contractWarningDedup
	contractWarningsOnce sync.Once
	// runOrchestratorOverride is a deterministic test seam for continuation
	// and recovery integration tests; production coordinators leave it nil.
	runOrchestratorOverride func(context.Context, *agent.AgentDef, string) (string, []fantasy.StepResult, error)
	// workerAgentOverride is a deterministic integration-test seam; production
	// execution always creates the configured worker agent.
	workerAgentOverride fantasy.Agent
	repairAgentOverride fantasy.Agent

	// Decoupled sub-services (§17 struct-level interface decoupling)
	planner             Planner
	sessionStore        SessionStore
	policyEngine        PolicyEngine
	repairController    *RepairController
	authorizationPolicy AuthorizationPolicy
	secretRegistry      *tools.SecretRegistry
	ollamaWebKeyPresent bool
	contextCompiler     ContextCompiler
	agentPool           AgentPool
	workflowEngine      WorkflowEngine
	eventJournal        EventJournal
	toolResolver        ToolResolver
	modelRuntime        ModelRuntime
	subagentRegistry    *SubagentRegistry
	executionRegistry   *ExecutionRegistry
	experienceProcessor ExperienceProcessor
	phaseWorkflow       *runtimeWorkflow
}

// SetUnattended enables unattended (no-human) mode: ask_user returns safe
// defaults, only explicitly-allowed tools may run, and path consent
// fast-denies instead of prompting a human who isn't there.
func (c *Coordinator) SetUnattended(v bool) {
	c.unattended = v
	tools.SetProcessUnattended(v)
}

// SetAutoApprove enables automatic selection of clearly safe ask_user options
// when one is available.
func (c *Coordinator) SetAutoApprove(v bool) { c.autoApprove = v }

// SetNoJournal disables the persistent task-result journal.
func (c *Coordinator) SetNoJournal(v bool) { c.noJournal = v }

// IsUnattended reports whether the coordinator is in unattended mode.
func (c *Coordinator) IsUnattended() bool { return c.unattended }

// IsAutoApprove reports whether ask_user should auto-select safe options when
// possible.
func (c *Coordinator) IsAutoApprove() bool { return c.autoApprove }

// SetBudget configures the run's wall-clock and cumulative-token ceilings.
// Zero values mean unlimited.
func (c *Coordinator) SetBudget(maxWallClockSeconds, maxTotalTokens int64) {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return
	}
	owner.budgetLedger.setLimits(maxWallClockSeconds, maxTotalTokens)
}

// SetAcceptance sets an optional shell command run when the coordinator
// finishes; a non-zero exit marks the run as not-accepted.
func (c *Coordinator) SetAcceptance(cmd string) error {
	spec := AcceptanceSpec{}
	if cmd != "" {
		spec.Commands = []string{cmd}
	}
	return c.SetAcceptanceSpecWithReason(spec, "set_acceptance")
}

// SetAcceptanceSpec sets an explicit AcceptanceSpec for run-level acceptance.
func (c *Coordinator) SetAcceptanceSpec(spec AcceptanceSpec) error {
	return c.SetAcceptanceSpecWithReason(spec, "set_acceptance_spec")
}

// SetAcceptanceSpecWithReason sets an explicit AcceptanceSpec with an audit reason and persists audit entries.
func (c *Coordinator) SetAcceptanceSpecWithReason(spec AcceptanceSpec, reason string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	spec = cloneAcceptanceSpec(spec)

	var oldSpec *AcceptanceSpec
	if c.acceptanceSpec != nil {
		oldCopy := cloneAcceptanceSpec(*c.acceptanceSpec)
		oldSpec = &oldCopy
	}

	oldSpecJSON := "none"
	if oldSpec != nil {
		if b, err := json.Marshal(oldSpec); err == nil {
			oldSpecJSON = string(b)
		}
	}
	newSpecJSON := ""
	if b, err := json.Marshal(spec); err == nil {
		newSpecJSON = string(b)
	}
	oldState := AcceptanceContractStateOf(oldSpec)
	newState := AcceptanceContractStateOf(&spec)

	goalModeStr := string(c.GoalMode())
	if valErr := validateAcceptanceWithRequest(&spec, goalModeStr, c.requestAcceptanceEnabled()); valErr != nil {
		rejectReason := fmt.Sprintf("%s (rejected: %v)", reason, valErr)
		if c.auditLogger != nil {
			c.auditLogger.LogAcceptanceRejected("coordinator", string(oldState), oldSpecJSON, string(newState), newSpecJSON, rejectReason)
		}
		c.persistAcceptanceAuditEvent("acceptance_contract_rejected", "rejected", oldState, oldSpecJSON, newState, newSpecJSON, rejectReason)
		c.report(c.newEvent("acceptance_contract_rejected").
			withData(map[string]any{
				"old_spec":  oldSpec,
				"new_spec":  spec,
				"old_state": oldState,
				"new_state": newState,
				"reason":    reason,
				"status":    "rejected",
				"error":     valErr.Error(),
			}).
			withMessage(fmt.Sprintf("acceptance contract update rejected. reason: %s, error: %v", reason, valErr)))
		c.emitEvent("acceptance_contract_rejected", "coordinator", "", map[string]interface{}{
			"old_spec": oldSpec, "new_spec": spec, "old_state": oldState, "new_state": newState,
			"reason": reason, "status": "rejected", "error": valErr.Error(),
		})
		return valErr
	}

	message := fmt.Sprintf("acceptance contract set. reason: %s", reason)
	if c.acceptanceContractFixed && c.acceptanceSpec != nil {
		message = fmt.Sprintf("acceptance contract modified after run start. reason: %s", reason)
	}
	// A normal initial configured contract is initialization, not a
	// modification event. An explicit initial empty contract is retained as an
	// audit event because it must remain distinguishable from no contract.
	if (c.acceptanceContractFixed && c.acceptanceSpec != nil) ||
		(oldState == AcceptanceContractUnset && newState == AcceptanceContractEmpty) {
		c.report(c.newEvent("acceptance_contract_modified").
			withData(map[string]any{
				"old_spec":  oldSpec,
				"new_spec":  spec,
				"old_state": oldState,
				"new_state": newState,
				"status":    "accepted",
				"reason":    reason,
			}).
			withMessage(message))
	}
	if c.auditLogger != nil {
		c.auditLogger.LogAcceptanceChange(audit.EventAcceptanceModified, "accepted", "coordinator", string(oldState), oldSpecJSON, string(newState), newSpecJSON, reason)
	}
	c.persistAcceptanceAuditEvent("acceptance_contract_modified", "accepted", oldState, oldSpecJSON, newState, newSpecJSON, reason)

	c.acceptanceContractRevision++
	revision := AcceptanceContractRevision{
		Revision:  c.acceptanceContractRevision,
		Timestamp: time.Now().Format(time.RFC3339Nano),
		OldSpec:   oldSpec,
		NewSpec:   spec,
		Reason:    reason,
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		sd.AcceptanceContractRevisions = append(sd.AcceptanceContractRevisions, revision)
		return nil
	}); err == nil {
		// SetAcceptanceSpecWithReason holds c.mu for its whole transaction;
		// resolving SessionStore here would attempt a nested c.mu.RLock.
		store := c.sessionStore
		if store == nil {
			store = &defaultSessionStore{c: c}
		}
		c.sessionMu.Lock()
		if c.session != nil && c.sessionData != nil {
			_ = store.SaveSession(c.session.Workspace, c.sessionData)
		}
		c.sessionMu.Unlock()
	}
	c.emitEvent("acceptance_contract_modified", "coordinator", "", map[string]interface{}{
		"revision": revision.Revision, "old_spec": oldSpec, "new_spec": spec,
		"old_state": oldState, "new_state": newState, "reason": reason,
	})

	specCopy := cloneAcceptanceSpec(spec)
	c.acceptanceSpec = &specCopy
	if len(spec.Commands) > 0 {
		c.acceptanceCmd = spec.Commands[0]
	}
	c.acceptanceContractFixed = true
	return nil
}

func (c *Coordinator) persistAcceptanceAuditEvent(event, status string, oldState AcceptanceContractState, oldSpecJSON string, newState AcceptanceContractState, newSpecJSON, reason string) {
	if c.session == nil || c.session.Workspace == "" {
		return
	}
	auditDir := filepath.Join(c.session.Workspace, "logs")
	_ = os.MkdirAll(auditDir, 0o755)
	auditPath := filepath.Join(auditDir, "acceptance_audit.jsonl")

	rec := map[string]any{
		"timestamp": time.Now().Format(time.RFC3339Nano),
		"event":     event,
		"status":    status,
		"team":      c.session.Config.Name,
		"old_state": oldState,
		"old_spec":  oldSpecJSON,
		"new_state": newState,
		"new_spec":  newSpecJSON,
		"reason":    reason,
	}
	encoded, err := json.Marshal(rec)
	if err != nil {
		return
	}
	b, err := utils.RedactJSONCompact(encoded)
	if err != nil {
		return
	}
	f, err := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// LastRunResult returns the last computed RunResult for this coordinator.
func (c *Coordinator) LastRunResult() *RunResult {
	c.lastRunResultMu.RLock()
	defer c.lastRunResultMu.RUnlock()
	return c.lastRunResult
}

// ExecutionRunIDs returns the run identities allocated during this
// coordinator instance's lifetime in allocation order. The returned slice is
// detached from coordinator state and is safe for callers to retain.
func (c *Coordinator) ExecutionRunIDs() []string {
	if c == nil {
		return nil
	}
	c.executionRunHistoryMu.RLock()
	defer c.executionRunHistoryMu.RUnlock()
	return slices.Clone(c.executionRunHistory)
}

// SetInvocationID binds subsequent execution runs to the operator-visible CLI
// invocation that owns them. Callers may update it between public Run calls,
// as the interactive chat command does for each independently reviewable turn.
func (c *Coordinator) SetInvocationID(invocationID string) {
	if c == nil {
		return
	}
	invocationID = strings.TrimSpace(invocationID)
	c.invocationIDMu.Lock()
	c.invocationID = invocationID
	c.invocationIDMu.Unlock()
	if c.eventStore != nil {
		c.eventStore.SetInvocationID(invocationID)
	}
}

func (c *Coordinator) currentInvocationID() string {
	if c == nil {
		return ""
	}
	c.invocationIDMu.RLock()
	defer c.invocationIDMu.RUnlock()
	return c.invocationID
}

// SetLastRunResult sets the computed RunResult for this coordinator.
func (c *Coordinator) SetLastRunResult(res *RunResult) {
	if c == nil {
		return
	}
	if res != nil && c.decisionTerminalEnabled() && terminalCandidateWantsSuccess(res) && !c.terminalPreparationAuthorized(res) {
		res = blockDecisionTerminalCandidate(res, ReasonDecisionTerminalPreparationMissing)
	}
	// This method is deliberately a projection seam, never a terminal
	// decision point. In particular it must not elect a candidate or prepare a
	// terminal result: an active invocation may still be before its acceptance,
	// evidence, and reliability boundaries.
	c.setLastRunResultInMemory(res)
	c.terminalLifecycleMu.Lock()
	active := c.terminalLifecycleRunID != ""
	confirmed := c.terminalLifecycleState == terminalLifecycleCommitted
	c.terminalLifecycleMu.Unlock()
	if res != nil && (!active || confirmed) {
		// Compatibility callers may use this API outside an invocation. These
		// are ordinary in-memory result annotations, not terminal election.
		res.Worksets = c.WorksetGroupStates()
		c.annotateRunCompletionSemantics(res)
	}
	if active && !confirmed {
		// Keep an ephemeral in-memory value available to the terminal owner and
		// defer path, but never let an unconfirmed result enter the session checkpoint.
		return
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		sd.RunResult = res
		return nil
	}); err != nil {
		return
	}
	_ = c.persistSession("persist confirmed run result")
}

func (c *Coordinator) setLastRunResultInMemory(res *RunResult) {
	c.lastRunResultMu.Lock()
	c.lastRunResult = res
	c.lastRunResultMu.Unlock()
}

// annotateRunCompletionSemantics projects canonical task/result evidence onto
// the terminal result. It never upgrades a review to fixed_and_verified based
// on prose or advisory acceptance.
func (c *Coordinator) annotateRunCompletionSemantics(res *RunResult) {
	if c == nil || res == nil {
		return
	}
	res.AcceptanceAdvisory = c.ExecutionProfile().AcceptanceMode == AcceptanceAdvisory && !c.requestAcceptanceEnabled()
	if c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return
	}
	items := c.taskTracker.TodoList().Items()
	if len(items) == 0 || res.GoalMode != GoalModeExploratory {
		return
	}
	allDone := true
	for _, item := range items {
		if item == nil || item.Status != TaskDone {
			allDone = false
			continue
		}
		if item.TypedResult != nil && len(item.TypedResult.Findings) > 0 {
			res.FindingsPresent = true
		}
	}
	res.CompletedReview = allDone
	// An exploratory review cannot establish an implementation outcome. This
	// stays false even if its advisory acceptance command passed.
	res.FixedAndVerified = false
}

// SetRollback sets an optional shell command run on acceptance failure in unattended mode.
func (c *Coordinator) SetRollback(cmd string) { c.rollbackCmd = cmd }

// tokenBudgetRoot returns the coordinator that owns the run-wide token ledger.
// Extra-model coordinators share the parent run's budget, while ordinary test
// and direct coordinators remain self-owned.
func (c *Coordinator) tokenBudgetRoot() *Coordinator {
	if c == nil {
		return nil
	}
	root := c
	for root.tokenBudgetOwner != nil && root.tokenBudgetOwner != root {
		root = root.tokenBudgetOwner
	}
	return root
}

// TokensUsed returns the cumulative LLM token count observed so far.
func (c *Coordinator) TokensUsed() int64 {
	if root := c.tokenBudgetRoot(); root != nil {
		return root.budgetLedger.TokensUsed()
	}
	return 0
}

// addStepTokens accumulates token usage from a set of agent steps. Some
// providers report no usage at all (observed: minimax via ollama returned
// tokens_in/out=0 for every response); estimate from message bytes in that
// case so token budgets are not silently blind for most of a run.
func (c *Coordinator) addStepTokens(steps []fantasy.StepResult) int64 {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return 0
	}
	var total int64
	for _, s := range steps {
		if s.Usage.TotalTokens > 0 {
			total += s.Usage.TotalTokens
			continue
		}
		est := 0
		for _, m := range s.Messages {
			est += messageTextSize(m)
		}
		total += int64(est / 4)
	}
	owner.budgetLedger.addTokens(total)
	return total
}

// budgetExceeded reports whether any configured budget (wall-clock or tokens)
// has been exceeded, along with a human-readable reason.
func (c *Coordinator) budgetExceeded() (bool, string) {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return false, ""
	}
	return owner.budgetLedger.Exceeded(owner.runBudgetElapsed())
}

type taskTiming struct {
	mu        sync.Mutex
	taskStart time.Time
	toolTime  time.Duration
	toolStart time.Time
	counting  bool
}

func (t *taskTiming) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.taskStart = time.Now()
	t.toolTime = 0
	t.counting = true
}

func (t *taskTiming) beginTool() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counting {
		t.toolStart = time.Now()
	}
}

func (t *taskTiming) endTool() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counting && !t.toolStart.IsZero() {
		t.toolTime += time.Since(t.toolStart)
		t.toolStart = time.Time{}
	}
}

func (t *taskTiming) snapshot() (duration, modelTime, toolTime time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.taskStart.IsZero() {
		return 0, 0, 0
	}
	duration = time.Since(t.taskStart)
	toolTime = t.toolTime
	if !t.counting {
		return duration, 0, toolTime
	}
	modelTime = duration - toolTime
	if modelTime < 0 {
		modelTime = 0
	}
	return
}

// RoleModels groups the resolved model IDs for the sidecar, guard, judge,
// and plan-reviewer roles. Passing this instead of adjacent string
// parameters prevents NewCoordinator callers from silently transposing
// same-typed positional arguments.
type RoleModels struct {
	Sidecar      string
	Guard        string
	Judge        string
	PlanReviewer string
}

type coordinatorParams struct {
	DecisionPrimitives      *catalog.Service
	ControlDecisions        *control.Service
	DecisionSidecars        *decisionSidecarResolver
	Session                 *TeamSession
	DefaultProviderURL      string
	DefaultProviderAPIKey   string
	MCPManager              *mcp.MCPToolManager
	ModelList               []config.ModelEntry
	RoleModels              RoleModels
	MaxConcurrent           int
	Verbose                 bool
	Think                   bool
	Direnv                  bool
	AllowedPaths            []string
	PathConsent             *tools.PathConsent
	HookRegistry            *hooks.HookRegistry
	RestrictedBash          bool
	RestrictedPath          string
	NoNet                   bool
	ForceMCP                bool
	ForcedSkillNames        []string
	PlanMode                bool
	AutoSkillsMode          bool
	OllamaWebTransport      http.RoundTripper // test-only seam; production always uses the default verified transport
	ProviderBoundaryFactory agent.ProviderBoundaryFactory
	DeferSemanticRetrieval  bool
	// RunInputModelAssignments carries the operator's explicit run inputs
	// so model-route selections are frozen with the execution policy.
	RunInputModelAssignments []RunInputAssignment
	OperatorSSHPolicy        *sshpolicy.OperatorPolicy
	SSHApprovals             *sshpolicy.ApprovalStore
	SSHApprovedScope         sshpolicy.ApprovedScope
}

// CoordinatorOption injects trusted construction dependencies. Options cannot
// be supplied through authored team configuration or changed during a run.
type CoordinatorOption func(*coordinatorParams) error

// WithDeferredSemanticRetrieval keeps background model work behind request
// admission. CLI callers use it while validating restored or new authorizations.
func WithDeferredSemanticRetrieval() CoordinatorOption {
	return func(params *coordinatorParams) error {
		params.DeferSemanticRetrieval = true
		return nil
	}
}

func WithProviderBoundaryFactory(factory agent.ProviderBoundaryFactory) CoordinatorOption {
	return func(params *coordinatorParams) error {
		if factory == nil {
			return errors.New("provider boundary factory is required")
		}
		if params.ProviderBoundaryFactory != nil {
			return errors.New("provider boundary factory is already configured")
		}
		params.ProviderBoundaryFactory = factory
		return nil
	}
}

func NewCoordinator(session *TeamSession, defaultProviderURL, defaultProviderAPIKey string, mcpManager *mcp.MCPToolManager, modelList []config.ModelEntry, roleModels RoleModels, maxConcurrent int, verbose bool, think bool, direnv bool, allowedPaths []string, pathConsent *tools.PathConsent, hookRegistry *hooks.HookRegistry, rbashMode bool, restrictedPath string, noNet bool, forceMCP bool, forcedSkillNames []string, planMode bool, autoSkillsMode bool, options ...CoordinatorOption) (*Coordinator, error) {
	params := coordinatorParams{
		Session: session, DefaultProviderURL: defaultProviderURL, DefaultProviderAPIKey: defaultProviderAPIKey,
		MCPManager: mcpManager, ModelList: modelList, RoleModels: roleModels,
		MaxConcurrent: maxConcurrent, Verbose: verbose, Think: think, Direnv: direnv,
		AllowedPaths: allowedPaths, PathConsent: pathConsent, HookRegistry: hookRegistry,
		RestrictedBash: rbashMode, RestrictedPath: restrictedPath, NoNet: noNet, ForceMCP: forceMCP,
		ForcedSkillNames: forcedSkillNames, PlanMode: planMode, AutoSkillsMode: autoSkillsMode,
	}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("nil coordinator option")
		}
		if err := option(&params); err != nil {
			return nil, err
		}
	}
	return newCoordinator(params, RuntimeServices{})
}

func newCoordinator(params coordinatorParams, services RuntimeServices) (*Coordinator, error) {
	if params.Session == nil {
		return nil, fmt.Errorf("coordinator session is required")
	}
	if err := ensureCoordinatorWorkspaceScope(params.Session); err != nil {
		return nil, err
	}
	if params.Session.Belief == nil {
		if err := compileTeamBelief(params.Session); err != nil {
			return nil, err
		}
	}
	if params.Session.DiagnosticLoop == nil {
		if err := compileTeamDiagnosticLoop(params.Session); err != nil {
			return nil, err
		}
	}
	decisionSidecars := &decisionSidecarResolver{defaultModel: params.RoleModels.Sidecar}
	decisionConfig, err := params.Session.ResolveDecisionRuntime()
	if err != nil {
		return nil, err
	}
	primitiveService, err := catalog.New(params.Session.Config.DecisionPrimitives, catalog.WithRuntimeConfig(decisionConfig), catalog.WithSidecarGenerator(decisionSidecars.generator))
	if err != nil {
		return nil, err
	}
	if err := validateDecisionPrimitiveGrants(params.Session); err != nil {
		return nil, err
	}
	params.DecisionPrimitives = primitiveService
	controlService, err := control.New(params.Session.EffectiveControlDecisions(), utils.RedactSecrets, control.WithRuntimeConfig(decisionConfig), control.WithSidecarGenerator(decisionSidecars.generator), control.WithPointSidecarModel(control.GuardReviewer, params.RoleModels.Guard))
	if err != nil {
		return nil, err
	}
	params.ControlDecisions = controlService
	params.DecisionSidecars = decisionSidecars
	c, err := newScopedCoordinator(params, services)
	if err != nil {
		return nil, err
	}
	decisionSidecars.bind(c)
	return c, nil
}

func ensureCoordinatorWorkspaceScope(session *TeamSession) error {
	if session.Scope.SubjectRoot != "" {
		return nil
	}
	fallbackSubject := session.Workspace
	if fallbackSubject == "" {
		fallbackSubject = session.Dir
	}
	if fallbackSubject == "" {
		return fmt.Errorf("coordinator workspace scope is required")
	}
	if err := session.SetCompatibilityWorkspaceScope(fallbackSubject); err != nil {
		return fmt.Errorf("initialize compatibility workspace scope: %w", err)
	}
	return nil
}

func newScopedCoordinator(params coordinatorParams, services RuntimeServices) (*Coordinator, error) {
	session := params.Session
	defaultProviderURL := params.DefaultProviderURL
	defaultProviderAPIKey := params.DefaultProviderAPIKey
	mcpManager := params.MCPManager
	modelList := params.ModelList
	roleModels := params.RoleModels
	maxConcurrent := params.MaxConcurrent
	verbose := params.Verbose
	think := params.Think
	direnv := params.Direnv
	allowedPaths := params.AllowedPaths
	pathConsent := params.PathConsent
	hookRegistry := params.HookRegistry
	rbashMode := params.RestrictedBash
	restrictedPath := params.RestrictedPath
	noNet := params.NoNet
	forceMCP := params.ForceMCP
	forcedSkillNames := params.ForcedSkillNames
	planMode := params.PlanMode
	autoSkillsMode := params.AutoSkillsMode

	projectDir := session.Scope.SubjectRoot
	secretRegistry := tools.NewSecretRegistry()
	utils.RegisterSecretRedactor(secretRegistry)
	registerProviderSecrets(secretRegistry, session, defaultProviderAPIKey)
	ollamaWebKey := strings.TrimSpace(os.Getenv("OLLAMA_API_KEY"))
	if ollamaWebKey != "" {
		if err := secretRegistry.Register(tools.SecretRef{Name: "ollama.web.api_key", Source: "OLLAMA_API_KEY environment", ExactValue: ollamaWebKey}); err != nil {
			return nil, fmt.Errorf("register Ollama web credential: %w", err)
		}
	}
	var coordinator *Coordinator
	restrictedSSH, sshInitErr := initRestrictedSSHRuntime(params, func(rec sshpolicy.DecisionRecord) {
		if coordinator == nil {
			return
		}
		msg := fmt.Sprintf("ssh %s target=%s op=%s policy=%s outcome=%s", rec.Decision, rec.TargetID, rec.OperationID, rec.PolicyVersion, rec.Outcome)
		if rec.DenialCategory != "" {
			msg += fmt.Sprintf(" category=%s", rec.DenialCategory)
		}
		coordinator.report(coordinator.newEvent("policy_decision").withTodoID(rec.TaskID).withMessage(msg))
	})
	if sshInitErr != nil {
		return nil, sshInitErr
	}
	var sshOpts []tools.ToolOption
	if restrictedSSH != nil {
		sshOpts = append(sshOpts, tools.WithRestrictedSSH(restrictedSSH))
	}
	toolOpts := []tools.ToolOption{
		tools.WithAllowedPaths(allowedPaths),
		tools.WithPathConsent(pathConsent),
		tools.WithArtifactOpener(func(ctx context.Context, ref string) (io.ReadCloser, error) {
			if coordinator == nil {
				return nil, fmt.Errorf("artifact resolver is not initialized")
			}
			return coordinator.openArtifactRef(ctx, ref)
		}),
		tools.WithWorkspaceName(filepath.Base(session.Workspace)),
		tools.WithHooks(hookRegistry),
		tools.WithRestrictedBash(rbashMode),
		tools.WithRestrictedPath(restrictedPath),
		tools.WithNetworkBlock(noNet),
		tools.WithForceMCP(forceMCP),
		tools.WithDirenv(direnv),
		tools.WithOllamaWebClient(ollamaweb.NewHTTPClient(ollamaWebKey, params.OllamaWebTransport)),
	}
	toolOpts = append(toolOpts, sshOpts...)
	coreTools := agent.BuildAllAgentTools(projectDir, toolOpts...)
	var pm *agent.ProviderManager
	var err error
	if params.ProviderBoundaryFactory == nil {
		pm, err = agent.NewProviderManager(defaultProviderURL, defaultProviderAPIKey, session.Config.Providers)
	} else {
		pm, err = agent.NewProviderManagerWithBoundaryFactory(defaultProviderURL, defaultProviderAPIKey, session.Config.Providers, params.ProviderBoundaryFactory)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create provider manager: %w", err)
	}
	c := &Coordinator{
		providerManager:           pm,
		session:                   session,
		mcpManager:                mcpManager,
		coreTools:                 coreTools,
		ollamaWebKeyPresent:       ollamaWebKey != "",
		decisionPrimitives:        params.DecisionPrimitives,
		decisionPrimitiveGate:     make(chan struct{}, 1),
		controlDecisions:          params.ControlDecisions,
		decisionSidecars:          params.DecisionSidecars,
		agentCache:                make(map[string]fantasy.Agent),
		agentToolNameCache:        make(map[string][]string),
		retrySuppressionsByReason: make(map[string]int),
		retrySuppressionSeen:      make(map[string]bool),
		verbose:                   verbose,
		think:                     think,
		taskTracker:               NewTaskTracker(),
		restoredTodoIDs:           make(map[string]struct{}),
		admittedTodoIDs:           make(map[string]struct{}),
		skills:                    session.Skills,
		projectDir:                projectDir,
		allowedPaths:              append([]string(nil), allowedPaths...),
		artifactStoreRoot:         session.Workspace,
		skillUsage:                make(map[string]*skillUsageState),
		delegatedTasks:            make(map[string]int),
		pendingPlans:              make(map[string]*PlanEntry),
		approvedOutputs:           make(map[string]string),
		approvedErrors:            make(map[string]error),
		taskResults:               make(map[string]*TaskResult),
		occurrenceControllers:     make(map[string]*taskOccurrenceController),
		stepReceipts:              NewExecutionStepReceiptRegistry(),
		taskAttempts:              make(map[string]int),
		toolPolicyVerdicts:        make(map[string]string),
		pendingDiagnosticPackets:  make(map[string]DiagnosticPacket),
		capabilityCache:           make(map[string]CapabilityResult),
		capabilityInflight:        make(map[string]chan CapabilityResult),
		modelList:                 modelList,
		modelProfileRuntime:       NewModelProfileRuntime(pm, noNet),
		sidecarModel:              roleModels.Sidecar,
		guardModel:                roleModels.Guard,
		judgeModel:                roleModels.Judge,
		planReviewerModel:         roleModels.PlanReviewer,
		maxConcurrent:             maxConcurrent,
		providerSemState:          &providerSemaphoreState{},
		backendSemState:           &backendSemaphoreState{},
		sessionTime:               time.Now(),
		hooks:                     hookRegistry,
		rbashMode:                 rbashMode,
		restrictedPath:            restrictedPath,
		noNet:                     noNet,
		forceMCP:                  forceMCP,
		forcedSkillNames: func() map[string]bool {
			m := make(map[string]bool)
			for _, n := range forcedSkillNames {
				trimmed := strings.TrimSpace(n)
				if trimmed != "" {
					m[strings.ToLower(trimmed)] = true
				}
			}
			return m
		}(),
		forcePlanFirst:         planMode,
		autoSkillsEnabled:      autoSkillsMode,
		restrictedSSH:          restrictedSSH,
		sshApprovedScope:       params.SSHApprovedScope,
		sshTaskSnapshots:       make(map[string]*sshpolicy.PolicySnapshot),
		sshBindings:            &restrictedSSHBindingCache{byKey: make(map[string]restrictedSSHBinding)},
		sessionToolPermissions: make(map[string]bool),
		skillDetector:          skill.NewSkillPatternDetector(5, 3, 10), // minFrequency=5, windowMin=3, windowMax=10
		skillGenerator:         skill.NewAutoSkillGenerator(filepath.Join(session.Dir, "skills")),
		skillPatternsDetected:  0,
		maxDrafts:              maxDraftsPerSession,
	}
	// Headless maintenance still reports progress to the watchdog. Install the
	// wrapper before any streaming callback can capture the default reporter.
	c.SetStatusReporter(func(StatusEvent) {})
	// Install the complete production service bundle before any dependent
	// callback or tool captures the coordinator, then apply only explicitly
	// injected seams.
	c.planner = &defaultPlanner{c: c}
	c.sessionStore = &defaultSessionStore{c: c}
	c.policyEngine = &defaultPolicyEngine{c: c}
	c.taskCache = newDefaultTaskCache(taskCacheDependenciesFor(c))
	c.evidenceService = &defaultEvidenceService{}
	c.repairController = NewRepairController()
	c.contextCompiler = &defaultContextCompiler{c: c}
	c.agentPool = &defaultAgentPool{c: c}
	c.workflowEngine = &defaultWorkflowEngine{c: c}
	c.eventJournal = eventStoreJournal{}
	c.toolResolver = &defaultToolResolver{c: c}
	c.modelRuntime = &defaultModelRuntime{c: c}
	c.subagentRegistry = newSubagentRegistryFor(c)
	c.executionRegistry = newExecutionRegistryFor(c)
	c.experienceProcessor = &defaultExperienceProcessor{c: c}
	c.setRuntimeServices(services)

	c.authorizationPolicy = defaultAuthorizationPolicy{}
	c.secretRegistry = secretRegistry
	c.structuredStepRunner = &coordinatorDeclaredToolRunner{c: c}
	coordinator = c
	// Context lookup is coordinator-owned so it can use the canonical router.
	// It still enters the exact same selection, policy, unattended, force-MCP,
	// and closed-sequence gates as every other worker tool.
	c.coreTools = append(c.coreTools, &contextQueryTool{coordinator: c}, &contextGetTool{coordinator: c}, &recallObservationTool{coordinator: c})
	phaseWorkflow, err := newRuntimeWorkflow(session)
	if err != nil {
		return nil, err
	}
	phaseWorkflow.setEventEmitter(func(eventType string, phase Phase, details LifecycleEventPayload) {
		details.Phase = string(phase)
		c.emitEvent(eventType, "runtime", "", details)
		c.persistRuntimeContextSnapshot(phase)
	})
	phaseWorkflow.setRepositoryRoot(c.projectDir)
	c.phaseWorkflow = phaseWorkflow

	if shouldWarnPromptWorkflowDeprecation(session) {
		fmt.Fprintln(os.Stderr, "Warning: prompt-defined workflow constraints are deprecated and will be removed in a future release. Please migrate to runtime-enforced Workflow ExecutionContext.")
	}

	effectiveGoalMode, err := ResolveEffectiveGoalMode(session.Config.GoalMode, session.Config.ExecutionProfile)
	if err != nil {
		return nil, fmt.Errorf("invalid effective goal mode: %w", err)
	}
	c.goalMode = effectiveGoalMode

	if session.Config.AcceptanceSpec != nil {
		if err := c.SetAcceptanceSpec(*session.Config.AcceptanceSpec); err != nil {
			return nil, err
		}
	} else if session.Config.Acceptance != "" {
		if err := c.SetAcceptance(session.Config.Acceptance); err != nil {
			return nil, err
		}
	} else if session.Config.RequestAcceptance {
		if err := c.SetAcceptanceSpec(AcceptanceSpec{RequireNoUnresolvedTasks: true}); err != nil {
			return nil, err
		}
	} else {
		if err := ValidateAcceptanceSpec(nil, string(effectiveGoalMode)); err != nil {
			return nil, err
		}
	}

	// Canonical context is now required for every coordinator. Refusing to run
	// without it prevents a fallback to legacy Markdown/JSONL truth after the
	// cutover; callers can repair workspace permissions and retry safely.
	repo, openErr := contextstore.OpenSQLite(filepath.Join(session.Workspace, "context.sqlite"))
	if openErr != nil {
		return nil, fmt.Errorf("open canonical context store: %w", openErr)
	}
	c.contextRepo = repo
	c.ownsContextRepo = true
	constructionComplete := false
	defer func() {
		if constructionComplete {
			return
		}
		// The semantic refresher reads repo, so it stops before the close.
		if c.ownsSemanticRuntime {
			c.semanticRuntime.Close()
		}
		_ = repo.Close()
		_ = c.closeAuditLogger()
	}()
	if err := c.loadAdoptedMemoryPolicy(context.Background()); err != nil {
		return nil, fmt.Errorf("load adopted memory policy: %w", err)
	}
	if err := c.initSemanticRetrieval(repo, noNet, params.DeferSemanticRetrieval); err != nil {
		return nil, err
	}
	c.sharedMemorySvc = NewSharedMemoryService(repo)
	// Routes and MCP action providers are bound before the policy snapshot,
	// which pins them.
	if err := c.bindPolicyTargets(); err != nil {
		return nil, err
	}
	if err := installRequestAcceptanceInput(session); err != nil {
		return nil, err
	}
	c.inputModelRoutes, err = runInputModelSelections(session.RunInputDefinitions, params.RunInputModelAssignments, session.Config.Name)
	if err != nil {
		return nil, err
	}
	executionPolicy, err := newExecutionPolicyState(c)
	if err != nil {
		return nil, fmt.Errorf("resolve execution policy snapshot: %w", err)
	}
	c.executionPolicy = executionPolicy
	c.costManager = newCostManager(executionPolicy.snapshot.Cost)
	if err := c.initAuditLogger(); err != nil {
		return nil, err
	}

	// Initialize SSH session manager
	c.sshSessionMgr = tools.NewSSHSessionManager()
	terminalSessionMgr, err := NewTerminalSessionManager(session.Workspace, func(eventType, taskID string, payload map[string]interface{}) {
		c.emitEvent(eventType, "terminal", taskID, payload)
	})
	if err != nil {
		return nil, fmt.Errorf("initialize terminal session manager: %w", err)
	}
	terminalSessionMgr.SetActiveTaskRoundChecker(c.isTerminalRoundActive)
	c.terminalSessionMgr = terminalSessionMgr

	c.coreTools = append(c.coreTools,
		&requestAgentTool{coordinator: c},
		&todoTool{coordinator: c},
		&loadSkillTool{coordinator: c},
		&stmWriteTool{coordinator: c},
		&ltmUpdateTool{coordinator: c},
		&teamInfoTool{coordinator: c},
		&terminalTool{coordinator: c},
		&terminalStartTool{coordinator: c},
		&terminalWriteTool{coordinator: c},
		&terminalReadTool{coordinator: c},
		&terminalWaitTool{coordinator: c},
		&terminalCloseTool{coordinator: c},
		&terminalListTool{coordinator: c},
		&terminalReconcileTool{coordinator: c},
		&reconcileTaskTool{coordinator: c},
	)
	c.coreTools = append(c.coreTools, c.decisionPrimitiveTools()...)

	// The model-facing memory tools are backed by context.sqlite.
	if c.contextRepo != nil {
		c.coreTools = append(c.coreTools,
			&memorySaveLTMWrapper{coordinator: c},
			&canonicalMemoryQueryTool{coordinator: c},
		)
	}

	tools.SetGuardReviewer(c.coreTools, c.reviewGuardCall)
	tools.SetPathReviewer(c.coreTools, c.reviewPathAccess)

	canonicalCompaction := initializeCoordinatorCompaction(c, session)
	if !planMode && !canonicalCompaction {
		restoreLegacyConversationProjection(c, session)
	}

	if pathConsent != nil {
		coordinator := c
		pathConsent.SetAgentInfoSource(func() tools.AgentInfo {
			return coordinator.GetCurrentAgentInfo()
		})
	}

	// Every tool an agent is shown must be in its runtime allowlist. Checking it
	// here costs nothing and surfaces a violation before the first model call,
	// rather than as a mid-run task failure that looks like a model mistake.
	if err := c.validateToolGrants(); err != nil {
		return nil, fmt.Errorf("tool grant validation failed: %w", err)
	}

	if c.auditLogger != nil {
		audit.SetDefault(c.auditLogger)
	}
	constructionComplete = true
	return c, nil
}

func (c *Coordinator) initAuditLogger() error {
	logger, err := audit.NewAuditLogger(c.session.Workspace, c.session.Config.Name)
	if err != nil {
		if c.restrictedSSH != nil {
			return fmt.Errorf("initialize restricted SSH audit log: %w", err)
		}
		// Legacy teams keep best-effort logging.
		return nil
	}
	logger.SetRedactor(c.SecretRegistry())
	c.auditLogger = logger
	c.ownsAuditLogger = true
	return nil
}

// initializeCoordinatorCompaction loads the canonical coordinator history and
// performs the one-way legacy promotion before NewCoordinator considers the
// compatibility projections. Keeping this recovery branch outside the large
// constructor preserves the same state machine while keeping construction
// reviewable and below the complexity lint threshold.
func initializeCoordinatorCompaction(c *Coordinator, session *TeamSession) bool {
	canonicalCompaction := false
	if state, exists, stateErr := LoadConversationCompactionState(session.Workspace); exists {
		canonicalCompaction = true
		c.compactionState = state
		if stateErr != nil {
			c.compactionRecoveryErr = stateErr
		}
	}
	if !canonicalCompaction {
		branchID := "main"
		if tree, treeErr := LoadSessionTree(session.Workspace); treeErr == nil && tree.ActiveBranch != "" {
			branchID = tree.ActiveBranch
		}
		if migrateErr := MigrateLegacyCompactionState(session.Workspace, branchID); migrateErr != nil {
			c.compactionRecoveryErr = migrateErr
			// A failed promotion is fail-closed. Do not fall back to the legacy
			// projections after migration has rejected their provenance.
			canonicalCompaction = true
		} else if state, migrated, loadErr := LoadConversationCompactionState(session.Workspace); migrated && loadErr == nil {
			canonicalCompaction = true
			c.compactionState = state
		}
	}
	return canonicalCompaction
}

func registerProviderSecrets(registry *tools.SecretRegistry, session *TeamSession, defaultKey string) {
	if registry == nil {
		return
	}
	if defaultKey != "" {
		_ = registry.Register(tools.SecretRef{Name: "provider.default.api_key", Source: "resolved provider configuration", ExactValue: defaultKey})
	}
	if session == nil {
		return
	}
	for name, provider := range session.Config.Providers {
		if provider.ProviderAPIKey == "" {
			continue
		}
		_ = registry.Register(tools.SecretRef{
			Name:       "provider." + name + ".api_key",
			Source:     "team provider configuration",
			ExactValue: provider.ProviderAPIKey,
		})
	}
	shared, _ := session.ResolveDecisionRuntime()
	if keyEnv := shared.SystemOne.APIKeyEnv; keyEnv != "" {
		_ = registry.Register(tools.SecretRef{Name: "decision_runtime.api_key", Source: "decision runtime credential environment", ExactValue: os.Getenv(keyEnv)})
	}
	for name, primitive := range session.Config.DecisionPrimitives {
		if primitive.APIKeyEnv != "" {
			_ = registry.Register(tools.SecretRef{Name: "decision." + name + ".api_key", Source: "decision credential environment", ExactValue: os.Getenv(primitive.APIKeyEnv)})
		}
	}
	mergedControl := control.Merge(session.GlobalControlDecisions, session.Config.ControlDecisions)
	if keyEnv := mergedControl.APIKeyEnv; keyEnv != "" {
		_ = registry.Register(tools.SecretRef{Name: "control_decisions.api_key", Source: "control decision credential environment", ExactValue: os.Getenv(keyEnv)})
	}
	for point, pointCfg := range mergedControl.Points {
		if pointCfg.APIKeyEnv != "" {
			_ = registry.Register(tools.SecretRef{Name: fmt.Sprintf("control_decisions.%s.api_key", point), Source: "control decision point credential environment", ExactValue: os.Getenv(pointCfg.APIKeyEnv)})
		}
	}
}

// RegisterProviderSecretsGlobally installs resolved provider credentials in a
// process-memory registry before session lifecycle files are generated. This
// covers archive/resume paths that run before NewCoordinator is constructed.
func RegisterProviderSecretsGlobally(session *TeamSession, defaultKey string) {
	registry := tools.NewSecretRegistry()
	registerProviderSecrets(registry, session, defaultKey)
	utils.RegisterSecretRedactor(registry)
}

// ResetConversation clears the accumulated coordinator conversation history so
// the next Run/ContinueWithPrompt starts fresh. Used by the chat REPL's /reset.
func (c *Coordinator) ResetConversation() {
	_ = c.ResetConversationChecked(context.Background())
}

// ResetConversationChecked persists media-aware context removal before
// reporting reset success. The legacy wrapper keeps its existing signature.
func (c *Coordinator) ResetConversationChecked(ctx context.Context) error {
	if err := c.persistMediaConversationReset(ctx); err != nil {
		c.markCompactionRecovery(err)
		return err
	}
	nextSource := c.resetConversationSourceIndex()
	c.conversationHistoryMu.Lock()
	c.conversationHistory = nil
	c.conversationHistorySourceCounts = nil
	c.conversationHistorySourceRanges = nil
	c.conversationHistorySourceOffset = nextSource
	c.conversationHistoryNextSourceIndex = nextSource
	c.conversationHistoryMu.Unlock()
	if err := c.mutateSessionData(func(sd *SessionData) error {
		sd.ConversationHistorySourceCounts = nil
		sd.ConversationHistorySourceRanges = nil
		sd.ConversationHistorySourceOffset = nextSource
		sd.ConversationHistoryNextSourceIndex = nextSource
		return nil
	}); err != nil {
		c.markCompactionRecovery(err)
		return err
	}
	if err := c.persistSession("persist reset conversation"); err != nil {
		c.markCompactionRecovery(err)
		return err
	}

	c.resetRoundState()
	return nil
}

// totalRounds returns the round count across the whole session, including
// rounds run before a continue/resume reset the per-run counter.
func (c *Coordinator) totalRounds() int {
	return c.baseRounds + c.round
}

func (c *Coordinator) resetRoundState() {
	c.wrapUpMu.Lock()
	defer c.wrapUpMu.Unlock()
	c.resetRoundStateLocked(true)
}

func (c *Coordinator) resetRoundStateLocked(clearWrapUp bool) {
	// Rounds already run must survive the reset: the session checkpoint's round count and
	// stm snapshots previously restarted at 0 on every continue, overwriting
	// history from earlier segments of the same session.
	c.baseRounds += c.round
	c.round = 0
	if clearWrapUp {
		c.wrapUp.Store(0)
		c.blockedWrapUpTasks = nil
	}
	c.acceptanceRecovery.Store(false)
	c.finishCalled.Store(false)
	c.finishRejectionMu.Lock()
	c.finishRejections = finishRejection{}
	c.finishRejectionMu.Unlock()
	c.continuationInterrupted.Store(false)
	c.initialToolCorrections.Store(0)
	c.delegatedTasksMu.Lock()
	c.delegatedTasks = make(map[string]int)
	c.blockedThisRound = nil
	c.delegatedTasksMu.Unlock()
}

// rememberBlockedThisRound records a task its worker reported blocked.
func (c *Coordinator) rememberBlockedThisRound(todoID string) {
	c.delegatedTasksMu.Lock()
	defer c.delegatedTasksMu.Unlock()
	if c.blockedThisRound == nil {
		c.blockedThisRound = make(map[string]bool)
	}
	c.blockedThisRound[todoID] = true
}

func (c *Coordinator) blockedInThisRound(todoID string) bool {
	c.delegatedTasksMu.Lock()
	defer c.delegatedTasksMu.Unlock()
	return c.blockedThisRound[todoID]
}

// resetRoundStatePreservingWrapUp resets per-invocation counters without
// erasing a Ctrl+C that arrived after the CLI published the active coordinator
// but before Run reached this boundary.
func (c *Coordinator) resetRoundStatePreservingWrapUp() {
	c.wrapUpMu.Lock()
	defer c.wrapUpMu.Unlock()
	c.resetRoundStateLocked(false)
}

func (c *Coordinator) resetRoundStateConsumingWrapUp() int32 {
	c.wrapUpMu.Lock()
	defer c.wrapUpMu.Unlock()
	wasWrapUp := c.wrapUp.Load()
	c.resetRoundStateLocked(true)
	return wasWrapUp
}

// SetStatusReporter wraps fn so every delivered StatusEvent also feeds the
// stall watchdog. This is the one place that can see every report call
// regardless of path: c.report(event) calls c.reportStatus directly, and the
// streaming callbacks in coordinator_task_run.go capture reportFn :=
// c.reportStatus once and call it many times per task. Wrapping here means
// touchActivity does not need to be added at each of those call sites, and
// cannot be forgotten at a future one.
func (c *Coordinator) SetStatusReporter(fn StatusReporter) {
	if fn == nil {
		return
	}
	c.reportStatus = func(event StatusEvent) {
		// The watchdog's own stall notification must not reset the idle
		// clock it is reporting on, or a persistent stall would only ever
		// produce a single dump.
		// Policy observations must not extend an otherwise idle run.
		if event.Type != runStallEventType && event.Type != "operation_policy" {
			c.touchActivity()
		}
		fn(event)
	}
}

func (c *Coordinator) Hooks() *hooks.HookRegistry {
	return c.hooks
}

func (c *Coordinator) report(event StatusEvent) {
	c.enrichStatusExecutionIdentity(&event)
	// Populate SSH session count automatically
	if c.sshSessionMgr != nil {
		event.SSHSessions = c.sshSessionMgr.Count()
	}
	if c.reportStatus != nil {
		c.reportStatus(event)
	}
}

// enrichStatusExecutionIdentity projects the immutable task target onto all
// task-level reporter paths. Status consumers must not reverse-engineer a
// backend from a model string, because qualified leaves are not authority.
func (c *Coordinator) enrichStatusExecutionIdentity(event *StatusEvent) {
	if c == nil || event == nil || event.TodoID == "" || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return
	}
	item := c.todoItemByID(event.TodoID)
	// ExecutionTarget always describes the worker. Surface the actual
	// submitter separately, including after local completion on restart.
	if event.Type == "done" && item != nil && item.ExecutionReceipt != nil {
		history := protocolRepairHistory(item.ExecutionReceipt)
		if n := len(history); n > 0 && history[n-1].Success {
			event.RepairModel = history[n-1].Model
		}
	}
	if item == nil || item.ExecutionTarget.IsZero() {
		return
	}
	event.ExecutionTarget = item.ExecutionTarget.String()
	event.Backend = item.ExecutionTarget.Backend
	event.Model = item.ExecutionTarget.Model
	if backend, err := c.ExecutionRegistry().ResolveBackend(item.ExecutionTarget.Backend); err == nil {
		event.BackendKind = string(backend.Kind())
	}
}

func (c *Coordinator) newEvent(eventType string) StatusEvent {
	teamName := ""
	if c.session != nil {
		teamName = c.session.Config.Name
	}
	return StatusEvent{Type: eventType, TeamName: teamName}
}

func (c *Coordinator) updateTodoTiming(todoID string, modelTime, toolTime time.Duration) {
	c.taskTracker.TodoList().UpdateTodoTiming(todoID, modelTime, toolTime)
}

func (c *Coordinator) SetWrapUp() {
	c.wrapUpMu.Lock()
	defer c.wrapUpMu.Unlock()
	c.wrapUp.Store(wrapUpFromGracefulRequest)
	c.SetCurrentStage("wrapping_up")
	c.persistPendingWrapUp("graceful wrap-up requested")
	c.report(c.newEvent("wrap_up_phase").withMessage("finishing active tasks"))
}

func (c *Coordinator) persistPendingWrapUp(reason string) {
	if c == nil || !c.hasDurableEventJournal() {
		return
	}
	c.executionEventsMu.RLock()
	runID := strings.TrimSpace(c.executionRunID)
	c.executionEventsMu.RUnlock()
	if runID == "" {
		return
	}
	c.terminalLifecycleMu.Lock()
	active := c.terminalLifecycleRunID == runID && c.terminalLifecycleState != terminalLifecycleCommitted
	c.terminalLifecycleMu.Unlock()
	if !active {
		return
	}
	checkpoint := PendingWrapUp{
		RunID: runID, BranchID: c.activeBranchID(), RequestedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Reason: utils.RedactSecrets(reason),
	}
	payload, err := json.Marshal(checkpoint)
	var durable RunEvent
	if err == nil {
		durable, err = c.EventJournal().Append(context.Background(), RunEvent{
			Type: string(EventWrapUpPhase), Actor: "operator", RunID: runID, BranchID: checkpoint.BranchID,
			IdempotencyKey: "wrap_up_phase:" + runID, Payload: payload,
		})
	}
	checkpoint.EventDurable = err == nil
	if err == nil {
		// An idempotent retry returns the original durable event. Reuse its
		// payload so the session checkpoint remains an exact projection instead of gaining
		// a later RequestedAt value that never existed in the event stream.
		if decodeErr := json.Unmarshal(durable.Payload, &checkpoint); decodeErr != nil {
			err = fmt.Errorf("decode durable wrap-up event: %w", decodeErr)
		} else {
			checkpoint.EventDurable = true
		}
	}
	if err != nil {
		checkpoint.Reason = utils.RedactSecrets("wrap-up event persistence failed: " + err.Error())
		c.dualWriteFailures.Add(1)
	}
	if mutateErr := c.mutateSessionData(func(sd *SessionData) error {
		sd.PendingWrapUp = &checkpoint
		return nil
	}); mutateErr != nil {
		return
	}
	if persistErr := c.persistSession("persist pending wrap-up checkpoint"); persistErr != nil {
		log.Printf("warning: persist pending wrap-up checkpoint failed: %v", persistErr)
	}
}

func (c *Coordinator) IsWrapUp() bool {
	return c.wrapUp.Load() != 0
}

func (c *Coordinator) TaskTracker() *TaskTracker {
	return c.taskTracker
}

func (c *Coordinator) SetTaskTracker(tracker *TaskTracker) {
	c.taskTracker = tracker
}

// TerminalManager exposes the coordinator-owned terminal resource manager.
// Callers must bind requests to the current TODO ID via WithTerminalTaskID.
func (c *Coordinator) TerminalManager() TerminalManager {
	if c == nil {
		return nil
	}
	return c.terminalSessionMgr
}

func (c *Coordinator) SetStepConfirmFn(fn func(context.Context, []TaskDef) (bool, error)) {
	c.stepConfirmFnMu.Lock()
	defer c.stepConfirmFnMu.Unlock()
	c.stepConfirmFn = fn
}

// buildAgentTaskProperties returns the JSON schema properties map for a task
// item in the "agent" tool. When hasModelList is false the "model" field is
// omitted so the coordinator cannot (and does not need to) specify a model;
// each agent's model is determined by its own configuration instead.
// sharedDir is the absolute path to the workspace shared/ directory.
func buildAgentTaskProperties(workerNames []string, hasModelList bool, sharedDirPath string, capabilityNames []string, allowContextFiles bool) map[string]any {
	contextFilesDesc := "Optional files from the shared directory to provide as context"
	if sharedDirPath != "" {
		contextFilesDesc = fmt.Sprintf("Optional files from the shared directory (%s) to provide as context", sharedDirPath)
	}
	props := map[string]any{
		"image_inputs": map[string]any{
			"type": "array", "minItems": 1, "maxItems": media.MaxCount,
			"description": "Ordered image occurrences selected only from this invocation's authorized image metadata. Each entry requires turn_id and part_index. Repeated selections are preserved. Omit this field for text-only work; paths, CAS identifiers and media bindings are not accepted.",
			"items": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"turn_id":    map[string]any{"type": "string", "minLength": 1},
					"part_index": map[string]any{"type": "integer", "minimum": 0},
				},
				"required": []string{"turn_id", "part_index"},
			},
		},
		"agent":         map[string]any{"type": "string", "enum": workerNames, "description": "Agent name for a new task. Do not select a worker whose prior task is already successful; retrieve its result with team_info/task_result instead."},
		"goal":          map[string]any{"type": "string", "description": "The desired OUTCOME — what should be achieved. Do NOT include implementation details (file paths, function names, step-by-step instructions). Workers are specialists who determine their own approach."},
		"constraints":   map[string]any{"type": "string", "description": "Non-obvious constraints the worker MUST respect (e.g., 'must use Python 3.11', 'cannot modify the public API'). Do NOT include obvious project conventions."},
		"plan_first":    map[string]any{"type": "boolean", "description": "If true, the agent must draft a task execution plan and call submit_plan before doing any work. Use this for complex tasks where you want to review the approach before execution. After receiving the plan, call approve_plan, modify_plan, or reject_plan."},
		"summarize":     map[string]any{"type": "boolean", "description": "If true, summarize the agent's output before returning. Use for tasks that produce verbose output where only key points matter."},
		"output_mode":   map[string]any{"type": "string", "enum": []string{"summary", "verbatim"}, "description": "Output contract. Use verbatim when complete tool output is required: hufu captures a transcript artifact and returns its compact manifest instead of asking the worker to reproduce raw output."},
		"sidecar":       map[string]any{"type": "boolean", "description": "If true, execute this task directly via the sidecar model instead of an agent. Use for simple, tool-free tasks that need a quick response."},
		"context_files": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": contextFilesDesc},
		"evidence_from": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "IDs of completed tasks from earlier batches whose results this task checks, such as the review that reported the finding a critic confirms. The worker receives those results and may read the artifacts those tasks were given.",
		},
		"depends_on": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "integer"},
			"description": "0-based indices of tasks in this call's tasks array that must complete before this task starts. Example: [{agent:\"researcher\",goal:\"find X\"},{agent:\"coder\",goal:\"implement X\",depends_on:[0]}] — the coder waits for the researcher to finish.",
		},
		"on_failure": map[string]any{
			"type":        "integer",
			"description": "0-based index of an earlier task in this call's tasks array to reset and rerun when this task fails; this task and everything that depends on the reset task rerun afterwards, bounded by max_retries (default 1).",
		},
		"pipeline": map[string]any{
			"type":        "boolean",
			"description": "If true, this task waits for the immediately previous task in this tasks array (shorthand for depends_on:[i-1]). Ignored on the first task. Use for simple linear chains A→B→C instead of writing depends_on indices.",
		},
		"verify": map[string]any{
			"type":        "string",
			"description": "Legacy fallback: use only when the check cannot be expressed by verify_spec. It accepts a runnable shell command (e.g. 'go build ./...') and runs after the agent reports success; a non-zero exit fails the task and triggers a retry. `test -f` and `test -d` retain shell semantics; only unambiguous `test -e` checks are translated to typed verification.",
		},
		"verify_mode": map[string]any{"type": "string", "enum": []string{"success", "expected_failure", "observation"}, "description": "Legacy verify mode; prefer mode inside verify_spec."},
		"verify_spec": map[string]any{
			"type":        "object",
			"description": "Preferred typed verification contract. Use this by default for file/path checks and JSON assertions; use command_exit only when a shell command is genuinely required. Supports command_exit, file_exists, file_absent, and json_assert. Takes precedence over legacy verify/verify_mode.",
			"properties": map[string]any{
				"type": map[string]any{
					"type":        "string",
					"enum":        []string{"command_exit", "file_exists", "file_absent", "json_assert"},
					"description": "Verification type: command_exit (run a shell command), file_exists (assert a file/dir exists), file_absent (assert a path does not exist), json_assert (read JSON and assert field values).",
				},
				"command": map[string]any{"type": "string", "description": "Shell command to run (required for command_exit, optional for json_assert to produce the JSON)."},
				"path":    map[string]any{"type": "string", "description": "File or directory path (required for file_exists/file_absent; the JSON file path for json_assert)."},
				"mode":    map[string]any{"type": "string", "enum": []string{"success", "expected_failure", "observation"}, "description": "Verification mode: success (default, pass on exit 0), expected_failure (pass on non-zero), observation (record evidence, never fails task)."},
				"assertions": map[string]any{
					"type":        "array",
					"description": "Required for json_assert. Each entry has 'path' (dot-separated JSON key, e.g. 'status.code') and 'equals' (expected scalar value).",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path":   map[string]any{"type": "string"},
							"equals": map[string]any{"description": "Expected scalar value (string, number, or boolean)"},
						},
					},
				},
			},
		},
		"adversarial_verify": map[string]any{
			"type":        "integer",
			"description": "Optional number of skeptic LLM verifiers (1-3, odd recommended) that independently try to refute the result after the task succeeds. If a majority refutes, the task fails and retries with the refutation as feedback. Use for high-stakes tasks where 'verify' alone cannot check quality.",
		},
		"execution": map[string]any{
			"type":        "object",
			"description": "Execution contract. Use steps for artifact-producing workflows that require validator receipts, bounded pre-mutation repair, digest freeze, mutation, and verification. tool_sequence remains the legacy exact call budget for atomic tasks and cannot be combined with steps. tool_input_sequence can require JSON input fields. tool_input_field and tool_input_value_sequence are a paired scalar form permitted only for homogeneous tool sequences; for any mixed sequence (including a non-submit tool followed by submit_result), use tool_input_sequence or omit all input constraints. tool_expected_exit_codes declares expected non-zero observation outcomes such as timeout exit 124, so bounded discovery can continue without weakening other failures.",
			"properties": map[string]any{
				"kind": map[string]any{
					"type":        "string",
					"enum":        []string{"inline", "process", "interactive", "external"},
					"description": "Execution kind: inline (default), process, interactive, external.",
				},
				"requires_result": map[string]any{
					"type":        "boolean",
					"description": "If true, requires the worker to submit a structured task result.",
				},
				"requires_verification": map[string]any{
					"type":        "boolean",
					"description": "If true, requires an objective verifier contract (e.g. verify command).",
				},
				"allows_replay": map[string]any{
					"type":        "boolean",
					"description": "If true, task allows replay upon protocol/execution failure.",
				},
				"forbid_artifacts": map[string]any{
					"type":        "boolean",
					"description": "If true, submit_result must omit artifacts; Hufu rejects artifact declarations before accepting the result.",
				},
				"tool_sequence": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string", "description": "Tool name only; do not include whitespace or shell command text."},
					"description": "Optional exact tool-call sequence for an atomic task. It is the complete call budget, not a tool-type summary: include one entry per call in order (repeat bash for every bash call and include write when the task writes a file), then end with submit_result. Hufu exposes only these tools and rejects empty or whitespace-containing names, out-of-order calls, and extra calls.",
				},
				"tool_input_sequence": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "object"},
					"description": "Optional required JSON fields for each tool_sequence slot. It must have the same length; use an empty object for an unconstrained slot. Hufu denies a call that omits or changes a declared field before it runs.",
				},
				"tool_input_canonical_sequence": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "boolean"},
					"description": "Optional per-slot template-owned input binding. A true entry requires a same-length non-empty tool_input_sequence entry; Hufu replaces any model-authored input with that exact JSON object and records a policy decision. Use false for slots that need runtime-produced IDs or result content.",
				},
				"tool_input_transform_sequence": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional per-slot runtime-owned structural transform. It must align with tool_sequence; only Hufu-supported transform names are accepted. The transform runs after input binding and before the underlying tool, preserving the closed sequence.",
				},
				"tool_input_field": map[string]any{
					"type":        "string",
					"description": "Optional scalar input field, permitted only for a homogeneous tool_sequence. It requires a complete tool_input_value_sequence. For a mixed sequence, including submit_result with another tool, use per-slot tool_input_sequence or omit input constraints.",
				},
				"tool_input_value_sequence": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional required scalar values for tool_input_field, one per tool_sequence slot; use an empty string as wildcard. It is valid only with tool_input_field for a homogeneous sequence. For a mixed sequence, including submit_result with another tool, use per-slot tool_input_sequence or omit both scalar properties.",
				},
				"tool_expected_exit_codes": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "array", "items": map[string]any{"type": "integer", "description": "Non-zero process exit code."}},
					"description": "Optional expected non-zero process exit codes, one integer array per tool_sequence slot. Use an empty array when normal success-only handling is required. A declared code (for example timeout exit 124) is returned as normal observation evidence and the sequence continues.",
				},
				"steps": map[string]any{
					"type":        "array",
					"description": "Provider-neutral execution DAG. Validation may be repairable only before mutation; every mutation must consume an artifact frozen by an ancestor validator.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":         map[string]any{"type": "string"},
							"tool":       map[string]any{"type": "string"},
							"input":      map[string]any{"type": "object", "description": "Typed provider-specific input carried without interpretation by Hufu."},
							"depends_on": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"effect":     map[string]any{"type": "string", "enum": []string{"read", "produce", "validate", "mutate", "verify"}},
							"outputs": map[string]any{
								"type": "array",
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"name":   map[string]any{"type": "string"},
										"kind":   map[string]any{"type": "string", "enum": []string{"artifact", "fact", "receipt"}},
										"schema": map[string]any{"type": "string"},
										"path":   map[string]any{"type": "string", "description": "Optional artifact path used by the built-in declared-tool runner to compute the runtime digest."},
										"scope":  map[string]any{"type": "string", "enum": []string{"task", "secret"}},
									},
									"required": []string{"name"},
								},
							},
							"references": map[string]any{
								"type":        "array",
								"description": "Typed task-local references to successful dependency outputs; runtime resolves these without coordinator prose copying.",
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"target":  map[string]any{"type": "string"},
										"step_id": map[string]any{"type": "string"},
										"task_id": map[string]any{"type": "string", "description": "Alternative to step_id: successful dependency task id from this run_agents batch."},
										"output":  map[string]any{"type": "string"},
										"kind":    map[string]any{"type": "string", "enum": []string{"artifact", "fact", "receipt"}},
										"schema":  map[string]any{"type": "string"},
										"scope":   map[string]any{"type": "string", "enum": []string{"task", "secret"}},
									},
									"required": []string{"target", "output", "kind"},
								},
							},
							"consumes":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"on_failure":  map[string]any{"type": "string", "enum": []string{"terminal", "repairable"}},
							"max_repairs": map[string]any{"type": "integer", "minimum": 0},
						},
						"required": []string{"id", "tool", "effect"},
					},
				},
			},
		},
	}
	props["fact_refs"] = map[string]any{
		"type":        "array",
		"description": "Substitute {name} placeholders in THIS task's goal and constraints with a named fact, artifact, or receipt-verified runtime output from an earlier task. The runtime resolves these values without manual copying.",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":           map[string]any{"type": "string", "description": "Placeholder token substituted wherever {name} appears in this task's goal or constraints."},
				"task_id":        map[string]any{"type": "string", "description": "ID of the earlier task in this run that already submitted the value."},
				"fact":           map[string]any{"type": "string", "description": "Name of a fact that task declared in its own submit_result 'facts'. Set exactly one of fact, artifact, or runtime_output."},
				"artifact":       map[string]any{"type": "string", "description": "Description of an artifact that task declared in its own submit_result 'artifacts' (matched by exact description text), resolved to that artifact's path. Set exactly one of fact, artifact, or runtime_output."},
				"runtime_output": map[string]any{"type": "string", "description": "Exact name of a canonical runtime_outputs value from a completed runtime action with a matching current-run receipt and input snapshot. Set exactly one of fact, artifact, or runtime_output."},
			},
			"required": []string{"name", "task_id"},
		},
	}
	props["fan_out"] = map[string]any{
		"type":        "object",
		"description": "Expand this ONE task from an immutable workset artifact (or deprecated TSV compatibility source); the runtime substitutes bounded scalar bindings into goal_template itself. When fan_out is set, the goal field is ignored and the task's other fields apply unchanged to every expanded child.",
		"properties": map[string]any{
			"source": map[string]any{"type": "string", "description": "Deprecated workspace-relative TSV compatibility source."},
			"source_artifact": map[string]any{"type": "object", "description": "Immutable artifact declared by an earlier task.", "properties": map[string]any{
				"task_id": map[string]any{"type": "string"}, "artifact": map[string]any{"type": "string"},
			}, "required": []string{"task_id", "artifact"}},
			"goal_template": map[string]any{"type": "string", "description": "Goal text with bounded scalar binding placeholders. An unmatched placeholder fails before any child task is created."},
		},
		"required": []string{"goal_template"},
	}
	if len(capabilityNames) > 0 {
		props["requires"] = map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string", "enum": capabilityNames},
			"description": "Optional configured preflight capability names that must be available before this task starts. Do not use this for execution style; use execution.kind=interactive for interactive work.",
		}
	}
	if hasModelList {
		props["model"] = map[string]any{"type": "string", "description": "Model ID from Available Models to use for this task. Select the model whose strengths best match this task. If empty, the default team model will be used."}
		props["escalate"] = map[string]any{"type": "boolean", "description": "If true, each retry after a failure re-runs this task on the next stronger model in Available Models (ordered weakest→strongest). Start cheap tasks on a fast model with escalate:true so only failures pay for a stronger model. Not applicable to agents with extra-models or to agents bound to an execution route with several candidates, whose route already defines their fallback."}
	}
	if !allowContextFiles {
		delete(props, "context_files")
	}
	return props
}

func (c *Coordinator) RunAgentsTool() fantasy.AgentTool {
	return &runAgentsTool{coordinator: c}
}

// Sub-service interface getters and setters (§17 struct-level interface decoupling)

// Planner returns the Planner sub-service interface.
func (c *Coordinator) Planner() Planner {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.planner == nil {
		return &defaultPlanner{c: c}
	}
	return c.planner
}

// SetPlanner sets a custom Planner implementation.
func (c *Coordinator) SetPlanner(p Planner) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.planner = p
}

// SessionStore returns the SessionStore sub-service interface.
func (c *Coordinator) SessionStore() SessionStore {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.sessionStore == nil {
		return &defaultSessionStore{c: c}
	}
	return c.sessionStore
}

// SetSessionStore sets a custom SessionStore implementation.
func (c *Coordinator) SetSessionStore(ss SessionStore) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionStore = ss
}

// PolicyEngine returns the PolicyEngine sub-service interface.
func (c *Coordinator) PolicyEngine() PolicyEngine {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.policyEngine == nil {
		return &defaultPolicyEngine{c: c}
	}
	return c.policyEngine
}

// SetPolicyEngine sets a custom PolicyEngine implementation.
func (c *Coordinator) SetPolicyEngine(pe PolicyEngine) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.policyEngine = pe
}

// TaskCache returns the coordinator's task-result cache service. Coordinators
// assembled directly in tests receive the same production default lazily.
func (c *Coordinator) TaskCache() TaskCache {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.taskCache == nil {
		c.taskCache = newDefaultTaskCache(taskCacheDependenciesFor(c))
	} else if cache, ok := c.taskCache.(*defaultTaskCache); ok && cache.deps.isZero() {
		cache.deps = taskCacheDependenciesFor(c)
	}
	return c.taskCache
}

// SetTaskCache replaces the task-result cache service.
func (c *Coordinator) SetTaskCache(cache TaskCache) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.taskCache = cache
}

// EvidenceService returns the run evidence builder/finalizer.
func (c *Coordinator) EvidenceService() EvidenceService {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evidenceService == nil {
		c.evidenceService = &defaultEvidenceService{}
	}
	return c.evidenceService
}

// SetEvidenceService replaces the run evidence builder/finalizer.
func (c *Coordinator) SetEvidenceService(service EvidenceService) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evidenceService = service
}

// RepairController returns the coordinator's fail-closed recovery service.
func (c *Coordinator) RepairController() *RepairController {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.repairController == nil {
		c.repairController = NewRepairController()
	}
	return c.repairController
}

func (c *Coordinator) SetRepairController(rc *RepairController) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repairController = rc
}

func (c *Coordinator) AuthorizationPolicy() AuthorizationPolicy {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.authorizationPolicy == nil {
		return defaultAuthorizationPolicy{}
	}
	return c.authorizationPolicy
}

func (c *Coordinator) SetAuthorizationPolicy(policy AuthorizationPolicy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authorizationPolicy = policy
}

func (c *Coordinator) SecretRegistry() *tools.SecretRegistry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.secretRegistry == nil {
		return tools.NewSecretRegistry()
	}
	return c.secretRegistry
}

func (c *Coordinator) AuthorizeToolCall(ctx context.Context, req ToolAuthorizationRequest) (PolicyDecision, error) {
	decision, err := c.AuthorizationPolicy().AuthorizeToolCall(ctx, req)
	_ = c.emitEvent("policy_decision", "policy", "", map[string]interface{}{"kind": "tool", "agent": req.Agent, "tool": req.Tool, "decision": decision, "error": errorString(err)})
	return decision, err
}

func (c *Coordinator) AuthorizeMCPCall(ctx context.Context, req MCPAuthorizationRequest) (PolicyDecision, error) {
	decision, err := c.AuthorizationPolicy().AuthorizeMCPCall(ctx, req)
	_ = c.emitEvent("policy_decision", "policy", "", map[string]interface{}{"kind": "mcp", "agent": req.Agent, "server": req.Server, "tool": req.Tool, "decision": decision, "error": errorString(err)})
	return decision, err
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ContextCompiler returns the ContextCompiler sub-service interface.
func (c *Coordinator) ContextCompiler() ContextCompiler {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.contextCompiler == nil {
		return &defaultContextCompiler{c: c}
	}
	return c.contextCompiler
}

// SetContextCompiler sets a custom ContextCompiler implementation.
func (c *Coordinator) SetContextCompiler(cc ContextCompiler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contextCompiler = cc
}

// AgentPool returns the AgentPool sub-service interface.
func (c *Coordinator) AgentPool() AgentPool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.agentPool == nil {
		return &defaultAgentPool{c: c}
	}
	return c.agentPool
}

// SetAgentPool sets a custom AgentPool implementation.
func (c *Coordinator) SetAgentPool(ap AgentPool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.agentPool = ap
}

// WorkflowEngine returns the WorkflowEngine sub-service interface.
func (c *Coordinator) WorkflowEngine() WorkflowEngine {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.workflowEngine == nil {
		return &defaultWorkflowEngine{c: c}
	}
	return c.workflowEngine
}

// SetWorkflowEngine sets a custom WorkflowEngine implementation.
func (c *Coordinator) SetWorkflowEngine(we WorkflowEngine) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.workflowEngine = we
}

// EventJournal returns the coordinator's durable event boundary. Tests may
// inject a failing or in-memory journal without opening runtime.sqlite.
func (c *Coordinator) EventJournal() EventJournal {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.eventJournal != nil {
		return c.eventJournal
	}
	return eventStoreJournal{store: c.eventStore}
}

func (c *Coordinator) SetEventJournal(journal EventJournal) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.eventJournal = journal
}

func (c *Coordinator) ToolResolver() ToolResolver {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.toolResolver != nil {
		return c.toolResolver
	}
	return &defaultToolResolver{c: c}
}

func (c *Coordinator) SetToolResolver(resolver ToolResolver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.toolResolver = resolver
}

func (c *Coordinator) ModelRuntime() ModelRuntime {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.modelRuntime != nil {
		return c.modelRuntime
	}
	return &defaultModelRuntime{c: c}
}

func (c *Coordinator) SetModelRuntime(runtime ModelRuntime) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.modelRuntime = runtime
}

// configuredAgentProvidersFor builds the canonical external worker backends
// from the immutable team configuration. The scheduler consumes this map
// directly through ExecutionRegistry; the legacy SubagentRegistry is only a
// compatibility facade for callers that still resolve providers by name.
func configuredAgentProvidersFor(c *Coordinator) map[string]SubagentProvider {
	providers := make(map[string]SubagentProvider)
	for name, cfg := range configuredCodexProviderConfigs(c) {
		providers[name] = NewCodexSubagentProvider(c, name, cfg)
	}
	return providers
}

// newSubagentRegistryFor builds the legacy provider facade from the same
// canonical configured backend factory. It is retained for compatibility and
// tests; production scheduler dispatch does not consult it.
func newSubagentRegistryFor(c *Coordinator) *SubagentRegistry {
	registry := NewSubagentRegistry(NewHufuLocalSubagentProvider(c))
	for _, provider := range configuredAgentProvidersFor(c) {
		_ = registry.Register(provider)
	}
	return registry
}

// mergeCodexBackendConfig applies the built-in identity template while letting
// an explicit command or environment allowlist replace the corresponding
// vector atomically. Empty scalar fields inherit the built-in defaults.
func mergeCodexBackendConfig(base, override agent.SubagentProviderConfig) agent.SubagentProviderConfig {
	result := base
	if override.Type != "" {
		result.Type = override.Type
	}
	if len(override.Command) > 0 {
		result.Command = append([]string(nil), override.Command...)
	}
	if override.Protocol != "" {
		result.Protocol = override.Protocol
	}
	if override.StartupTimeout != "" {
		result.StartupTimeout = override.StartupTimeout
	}
	if override.InterruptGrace != "" {
		result.InterruptGrace = override.InterruptGrace
	}
	if override.ShutdownGrace != "" {
		result.ShutdownGrace = override.ShutdownGrace
	}
	if override.MaxEventBytes > 0 {
		result.MaxEventBytes = override.MaxEventBytes
	}
	if override.MaxTranscriptBytes > 0 {
		result.MaxTranscriptBytes = override.MaxTranscriptBytes
	}
	if override.ExecutionWorld != "" {
		result.ExecutionWorld = override.ExecutionWorld
	}
	if override.InheritEnv != nil {
		result.InheritEnv = append([]string(nil), override.InheritEnv...)
	}
	if override.MaxConcurrent > 0 {
		result.MaxConcurrent = override.MaxConcurrent
	}
	return enforceCodexBackendConcurrency(result)
}

func (c *Coordinator) SubagentRegistry() *SubagentRegistry {
	c.mu.RLock()
	if c.subagentRegistry != nil {
		defer c.mu.RUnlock()
		return c.subagentRegistry
	}
	c.mu.RUnlock()
	return newSubagentRegistryFor(c)
}

func (c *Coordinator) SetSubagentRegistry(registry *SubagentRegistry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subagentRegistry = registry
	// Legacy callers that inject only a provider registry still receive a
	// canonical execution registry, but the translation happens once at this
	// compatibility boundary. The scheduler never consults SubagentRegistry.
	if registry != nil && c.executionRegistry == nil {
		canonical := NewExecutionRegistry()
		if c.providerManager != nil {
			_ = registerLLMExecutionBackend(canonical, execution.OllamaBackendName, c.providerManager, NewHufuLocalSubagentProvider(c), c.AdmitExecutionPolicy)
		}
		for name, provider := range registry.Snapshot() {
			if name == localSubagentProviderName {
				continue
			}
			backend, err := NewAgentExecutionBackend(name, provider, coordinatorAgentExecutionCost{c: c})
			if err == nil {
				_ = canonical.Register(backend)
			}
		}
		c.executionRegistry = canonical
	}
}

// newExecutionRegistryFor is the unified worker runtime factory. LLM and
// external-agent backends are constructed from canonical team configuration;
// scheduler dispatch never treats the legacy provider registry as authority.
func newExecutionRegistryFor(c *Coordinator) *ExecutionRegistry {
	registry := NewExecutionRegistry()
	if c == nil {
		return registry
	}
	if c.providerManager != nil {
		runner := NewHufuLocalSubagentProvider(c)
		registered := map[string]bool{execution.OllamaBackendName: true, execution.LegacyLocalBackendName: true}
		_ = registerLLMExecutionBackend(registry, execution.OllamaBackendName, c.providerManager, runner, c.AdmitExecutionPolicy)
		if c.session != nil {
			for name := range c.session.Config.Providers {
				name = execution.CanonicalTargetBackendName(name)
				if name == "" || registered[name] {
					continue // registered once below as the built-in local LLM backend
				}
				if registerErr := registerLLMExecutionBackend(registry, name, c.providerManager, runner, c.AdmitExecutionPolicy); registerErr == nil {
					registered[name] = true
				}
			}
		}
		// ProviderManager is also used by compatibility/test constructors that
		// inject a configured provider map without copying those names into the
		// TeamConfig. Mirror its public effective-provider view into the same
		// canonical registry so those invocations do not fall back to local or
		// bypass registry admission. Production scheduler code still resolves
		// through this registry; ProviderManager remains an adapter detail.
		for _, provider := range c.providerManager.EffectiveProviderRefs() {
			name := execution.CanonicalTargetBackendName(provider.Name)
			if name == "" || registered[name] {
				continue
			}
			if registerErr := registerLLMExecutionBackend(registry, name, c.providerManager, runner, c.AdmitExecutionPolicy); registerErr == nil {
				registered[name] = true
			}
		}
	}
	providers := configuredAgentProvidersFor(c)
	for name, provider := range providers {
		backend, err := NewAgentExecutionBackend(name, provider, coordinatorAgentExecutionCost{c: c})
		if err == nil {
			_ = registry.Register(backend)
		}
	}
	return registry
}

func registerLLMExecutionBackend(registry *ExecutionRegistry, name string, manager *agent.ProviderManager, runner AttemptRunner, admitExecution func() error) error {
	backend, err := NewLLMExecutionBackend(name, manager, runner, admitExecution)
	if err != nil {
		return err
	}
	return registry.Register(backend)
}

func (c *Coordinator) ExecutionRegistry() *ExecutionRegistry {
	c.mu.RLock()
	if c.executionRegistry != nil {
		defer c.mu.RUnlock()
		return c.executionRegistry
	}
	c.mu.RUnlock()
	return newExecutionRegistryFor(c)
}

func (c *Coordinator) SetExecutionRegistry(registry *ExecutionRegistry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.executionRegistry = registry
}

func (c *Coordinator) ExperienceProcessor() ExperienceProcessor {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.experienceProcessor != nil {
		return c.experienceProcessor
	}
	return &defaultExperienceProcessor{c: c}
}

func (c *Coordinator) SetExperienceProcessor(processor ExperienceProcessor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.experienceProcessor = processor
}

// RuntimeServices returns the active coordinator capability bundle. The
// method is primarily an internal test seam; public construction remains
// backwards compatible through NewCoordinator.
func (c *Coordinator) RuntimeServices() RuntimeServices {
	return RuntimeServices{
		Planner:             c.Planner(),
		SessionStore:        c.SessionStore(),
		PolicyEngine:        c.PolicyEngine(),
		ContextCompiler:     c.ContextCompiler(),
		AgentPool:           c.AgentPool(),
		WorkflowEngine:      c.WorkflowEngine(),
		EventJournal:        c.EventJournal(),
		ToolResolver:        c.ToolResolver(),
		ModelRuntime:        c.ModelRuntime(),
		SubagentRegistry:    c.SubagentRegistry(),
		ExecutionRegistry:   c.ExecutionRegistry(),
		ExperienceProcessor: c.ExperienceProcessor(),
		TaskCache:           c.TaskCache(),
		Evidence:            c.EvidenceService(),
		RepairController:    c.RepairController(),
	}
}

// setRuntimeServices is the internal constructor-injection path. Nil fields
// retain the production default, so a test never needs to build a fake DI
// container merely to replace one service.
func (c *Coordinator) setRuntimeServices(services RuntimeServices) {
	if services.Planner != nil {
		c.SetPlanner(services.Planner)
	}
	if services.SessionStore != nil {
		c.SetSessionStore(services.SessionStore)
	}
	if services.PolicyEngine != nil {
		c.SetPolicyEngine(services.PolicyEngine)
	}
	if services.ContextCompiler != nil {
		c.SetContextCompiler(services.ContextCompiler)
	}
	if services.AgentPool != nil {
		c.SetAgentPool(services.AgentPool)
	}
	if services.WorkflowEngine != nil {
		c.SetWorkflowEngine(services.WorkflowEngine)
	}
	if services.EventJournal != nil {
		c.SetEventJournal(services.EventJournal)
	}
	if services.ToolResolver != nil {
		c.SetToolResolver(services.ToolResolver)
	}
	if services.ModelRuntime != nil {
		c.SetModelRuntime(services.ModelRuntime)
	}
	if services.SubagentRegistry != nil {
		c.SetSubagentRegistry(services.SubagentRegistry)
	}
	if services.ExecutionRegistry != nil {
		c.SetExecutionRegistry(services.ExecutionRegistry)
	}
	if services.ExperienceProcessor != nil {
		c.SetExperienceProcessor(services.ExperienceProcessor)
	}
	if services.TaskCache != nil {
		c.SetTaskCache(services.TaskCache)
	}
	if services.Evidence != nil {
		c.SetEvidenceService(services.Evidence)
	}
	if services.RepairController != nil {
		c.SetRepairController(services.RepairController)
	}
}

func (c *Coordinator) storeSubmittedTaskResult(todoID string, res *TaskResult) {
	if c == nil || todoID == "" || res == nil {
		return
	}
	identity, ok := c.activeTaskResultOccurrence(todoID)
	if !ok {
		identity, ok = c.deriveTrustedTaskResultOccurrence(todoID, res)
		if !ok {
			c.storeTrustedTaskResultSeed(todoID, res)
			return
		}
		c.openTaskOccurrence(identity)
		identity, ok = c.activeTaskResultOccurrence(todoID)
		if !ok {
			return
		}
	}
	if res.TaskID != "" && res.TaskID != identity.TaskID ||
		res.Attempt > 0 && res.Attempt != identity.Attempt ||
		res.Agent != "" && !strings.EqualFold(res.Agent, identity.Agent) {
		return
	}
	controller := c.occurrenceController(todoID)
	controller.mu.Lock()
	var stored *TaskResult
	if controller.result == nil && !controller.reserved {
		stored = cloneTaskResult(res)
		stored.TaskID = identity.TaskID
		stored.Attempt = identity.Attempt
		stored.Agent = identity.Agent
		controller.result = stored
	}
	controller.mu.Unlock()
	if stored != nil {
		if err := c.publishTaskResultProjection(identity, stored); err != nil {
			c.clearPublishedTaskResult(identity, stored)
		}
	}
}

func (c *Coordinator) storeTrustedTaskResultSeed(todoID string, res *TaskResult) {
	c.taskResultsMu.Lock()
	defer c.taskResultsMu.Unlock()
	if c.taskResults == nil {
		c.taskResults = make(map[string]*TaskResult)
	}
	if _, exists := c.taskResults[todoID]; exists {
		return
	}
	stored := cloneTaskResult(res)
	c.taskResults[todoID] = stored
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		_ = c.taskTracker.TodoList().SetTypedResult(todoID, stored)
	}
}

func (c *Coordinator) activeTaskResultOccurrence(todoID string) (submitResultRuntimeIdentity, bool) {
	controller := c.occurrenceController(todoID)
	if controller == nil {
		return submitResultRuntimeIdentity{}, false
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return controller.identity, controller.opened
}

// activeTaskResultOccurrenceExists returns true if the task has an active occurrence controller.
func (c *Coordinator) activeTaskResultOccurrenceExists(todoID string) bool {
	_, ok := c.activeTaskResultOccurrence(todoID)
	return ok
}

func sameTaskResultOccurrence(a, b submitResultRuntimeIdentity) bool {
	return a.RunID == b.RunID && a.TaskID == b.TaskID && a.Attempt == b.Attempt &&
		strings.EqualFold(a.Agent, b.Agent) && a.OccurrenceRevision == b.OccurrenceRevision && a.DispatchID == b.DispatchID
}

// openSubmittedTaskResult atomically closes the prior occurrence and opens a
// fresh first-valid-result latch for the supplied runtime occurrence.
func (c *Coordinator) openSubmittedTaskResult(identity submitResultRuntimeIdentity) {
	c.openTaskOccurrence(identity)
}

// storeSubmittedTaskResultForOccurrence is the only ingress used by the
// result sink. The occurrence comparison and first-result latch are one
// critical section; a retry cannot race a delayed prior-attempt submission.
func (c *Coordinator) storeSubmittedTaskResultForOccurrence(identity submitResultRuntimeIdentity, res *TaskResult) bool {
	if c == nil || res == nil || !validSubmitResultIdentity(identity) {
		return false
	}
	controller := c.occurrenceController(identity.TaskID)
	controller.mu.Lock()
	if !controller.opened || !sameTaskResultOccurrence(controller.identity, identity) || controller.result != nil || controller.reserved {
		controller.mu.Unlock()
		return false
	}
	stored := cloneTaskResult(res)
	stored.TaskID = identity.TaskID
	stored.Attempt = identity.Attempt
	stored.Agent = identity.Agent
	controller.result = stored
	controller.mu.Unlock()
	if err := c.publishTaskResultProjection(identity, stored); err != nil {
		c.clearPublishedTaskResult(identity, stored)
		return false
	}
	return true
}

func (c *Coordinator) deriveTrustedTaskResultOccurrence(todoID string, res *TaskResult) (submitResultRuntimeIdentity, bool) {
	if c == nil || res == nil {
		return submitResultRuntimeIdentity{}, false
	}
	runID := strings.TrimSpace(c.executionRunID)
	if runID == "" && c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		runID = strings.TrimSpace(c.taskTracker.TodoList().RunID())
	}
	if runID == "" {
		runID = "direct-" + todoID
	}
	attempt := res.Attempt
	if attempt <= 0 {
		attempt = c.currentTaskAttempt(todoID)
	}
	if attempt <= 0 {
		attempt = 1
	}
	agentName := strings.TrimSpace(res.Agent)
	revision := 1
	dispatchID := ""
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		for _, item := range c.taskTracker.TodoList().Items() {
			if item != nil && item.ID == todoID {
				if agentName == "" {
					agentName = strings.TrimSpace(item.Agent)
				}
				if item.OccurrenceRevision > 0 {
					revision = item.OccurrenceRevision
				}
				dispatchID = strings.TrimSpace(item.DispatchID)
				break
			}
		}
	}
	if dispatchID == "" {
		dispatchID = newTaskDispatchID()
	}
	return submitResultRuntimeIdentity{RunID: runID, TaskID: todoID, Attempt: attempt, Agent: agentName, OccurrenceRevision: revision, DispatchID: dispatchID}, runID != "" && agentName != ""
}

// clearSubmittedTaskResult removes the currently latched result. Retry setup
// must use openSubmittedTaskResult, which changes ownership and clears the
// slot atomically; clearing alone preserves the active occurrence so an old
// submission cannot become authoritative.
func (c *Coordinator) clearSubmittedTaskResult(todoID string) {
	controller := c.occurrenceController(todoID)
	if controller == nil {
		return
	}
	controller.mu.Lock()
	controller.result = nil
	controller.pending = nil
	controller.mu.Unlock()
	c.clearTaskResultProjection(todoID)
}

func (c *Coordinator) GetTaskResult(todoID string) *TaskResult {
	if controller := c.occurrenceController(todoID); controller != nil {
		controller.mu.Lock()
		result := cloneTaskResult(controller.result)
		controller.mu.Unlock()
		if result != nil {
			return result
		}
	}
	c.taskResultsMu.RLock()
	res := cloneTaskResult(c.taskResults[todoID])
	c.taskResultsMu.RUnlock()
	if res != nil {
		return res
	}
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		for _, item := range c.taskTracker.TodoList().Items() {
			if item.ID == todoID && item.TypedResult != nil {
				return cloneTaskResult(item.TypedResult)
			}
		}
	}
	return nil
}

// SetExecutionProfile sets the active execution profile for the coordinator.
func (c *Coordinator) SetExecutionProfile(profile ExecutionProfile) {
	if c == nil {
		return
	}
	// A team-level acceptance mode is an explicit contract and must remain
	// effective even when the team also selects a cache/session profile such as
	// fresh-session. Previously it only overrode the default profile, so a
	// blocking acceptance gate silently became advisory under a fresh profile.
	if c.session != nil {
		if mode := strings.ToLower(strings.TrimSpace(c.session.Config.AcceptanceMode)); mode != "" {
			switch AcceptanceMode(mode) {
			case AcceptanceAdvisory, AcceptanceBlocking:
				// A strict/unattended profile's blocking default is a safety
				// floor; a weaker team advisory setting must not downgrade it.
				if !(AcceptanceMode(mode) == AcceptanceAdvisory && profile.AcceptanceMode == AcceptanceBlocking) {
					profile.AcceptanceMode = AcceptanceMode(mode)
				}
			}
		}
	}
	c.executionProfileMu.Lock()
	c.executionProfile = profile
	c.executionProfileMu.Unlock()

	if profile.DisableTaskCache {
		c.SetCachePolicy(CacheBypass)
	} else if profile.DefaultCachePolicy != "" {
		c.SetCachePolicy(profile.DefaultCachePolicy)
	}

	if profile.DisableHistoricalMemory || profile.DisableHistoricalTaskReuse {
		c.conversationHistoryMu.Lock()
		c.conversationHistory = nil
		c.conversationHistorySourceCounts = nil
		c.conversationHistorySourceOffset = 0
		c.conversationHistoryMu.Unlock()
	}
}

// ExecutionProfile returns the active execution profile for the coordinator.
func (c *Coordinator) ExecutionProfile() ExecutionProfile {
	if c == nil {
		return BuiltinProfiles()[ProfileDefault]
	}
	c.executionProfileMu.RLock()
	defer c.executionProfileMu.RUnlock()
	if c.executionProfile.Name == "" {
		return BuiltinProfiles()[ProfileDefault]
	}
	return c.executionProfile
}

// SetGoalMode sets the active goal mode for the coordinator.
func (c *Coordinator) SetGoalMode(mode GoalMode) error {
	if c == nil {
		return nil
	}
	if mode != "" {
		parsed, err := ParseGoalMode(string(mode))
		if err != nil {
			return err
		}
		mode = parsed
	}
	if mode == GoalModeOutcome {
		// Validate before changing the mode so an exploratory coordinator cannot
		// transition into outcome mode while carrying a vacuous contract. Read
		// the contract under c.mu, matching SetAcceptance's lock order.
		c.mu.RLock()
		var spec *AcceptanceSpec
		if c.acceptanceSpec != nil {
			copy := cloneAcceptanceSpec(*c.acceptanceSpec)
			spec = &copy
		}
		c.mu.RUnlock()
		if err := validateAcceptanceWithRequest(spec, string(GoalModeOutcome), c.requestAcceptanceEnabled()); err != nil {
			return err
		}
	}
	c.goalModeMu.Lock()
	c.goalMode = mode
	c.goalModeMu.Unlock()
	return nil
}

// GoalMode returns the active goal mode for the coordinator.
func (c *Coordinator) GoalMode() GoalMode {
	if c == nil {
		return GoalModeOutcome
	}
	c.goalModeMu.RLock()
	mode := c.goalMode
	c.goalModeMu.RUnlock()
	if mode != "" {
		return mode
	}
	if c.session != nil && c.session.Config.GoalMode != "" {
		return GoalMode(c.session.Config.GoalMode)
	}
	prof := c.ExecutionProfile()
	if prof.DefaultGoalMode != "" {
		return prof.DefaultGoalMode
	}
	return GoalModeOutcome
}

func canonicalPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval)
	}
	return filepath.Clean(abs)
}

// ValidateWorkspaceIsolationPaths verifies workspace path isolation without requiring a fully initialized Coordinator.
func ValidateWorkspaceIsolationPaths(workspace, projectDir, teamDir, teamName string, prof ExecutionProfile) error {
	if !prof.RequireWorkspaceIsolation {
		return nil
	}
	if err := ValidateWorkspaceSeparation(workspace, projectDir); err != nil {
		return fmt.Errorf("workspace separation: %w", err)
	}

	cleanWS := canonicalPath(workspace)
	cleanProject := canonicalPath(projectDir)

	if cleanWS == "" || cleanProject == "" {
		return nil
	}

	isEqualOrDescendant := func(parent, child string) bool {
		if parent == child {
			return true
		}
		rel, err := filepath.Rel(parent, child)
		if err != nil {
			return false
		}
		return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}

	// 1. Control workspace cannot equal, be inside (descendant of), or be parent of subject project root.
	if isEqualOrDescendant(cleanProject, cleanWS) {
		return fmt.Errorf("RequireWorkspaceIsolation policy violation: workspace %q is inside or equal to subject project root %q", workspace, projectDir)
	}
	if isEqualOrDescendant(cleanWS, cleanProject) {
		return fmt.Errorf("RequireWorkspaceIsolation policy violation: subject project root %q is inside workspace %q", projectDir, workspace)
	}

	// 2. Control workspace cannot equal, be inside, or be parent of team definition directory (control dir).
	if teamDir != "" && teamName != "default" {
		cleanTeamDir := canonicalPath(teamDir)
		if cleanTeamDir != "" {
			if isEqualOrDescendant(cleanTeamDir, cleanWS) {
				return fmt.Errorf("RequireWorkspaceIsolation policy violation: workspace %q is inside or equal to team definition directory %q", workspace, teamDir)
			}
			if isEqualOrDescendant(cleanWS, cleanTeamDir) {
				return fmt.Errorf("RequireWorkspaceIsolation policy violation: team definition directory %q is inside workspace %q", teamDir, workspace)
			}
		}
	}
	return nil
}

// ValidateWorkspaceIsolation verifies that the active workspace is isolated from the project root if RequireWorkspaceIsolation is set.
func (c *Coordinator) ValidateWorkspaceIsolation() error {
	if c == nil || c.session == nil {
		return nil
	}
	return ValidateWorkspaceIsolationPaths(c.session.Workspace, c.projectDir, c.session.Dir, c.session.Config.Name, c.ExecutionProfile())
}

// ValidateResourceLocks verifies capability locks and workspace availability if RequireLockedResources is set.
func (c *Coordinator) ValidateResourceLocks(ctx context.Context) error {
	if c == nil {
		return nil
	}
	prof := c.ExecutionProfile()
	if !prof.RequireLockedResources {
		return nil
	}
	if c.session != nil {
		if err := EnsureWorkspaceDirs(c.session.Workspace); err != nil {
			return fmt.Errorf("RequireLockedResources policy violation: workspace lock check failed: %w", err)
		}
	}
	reqsMap := c.capabilityRequirementsByName()
	if len(reqsMap) > 0 {
		var reqList []agent.CapabilityRequirement
		for _, r := range reqsMap {
			reqList = append(reqList, r)
		}
		results, err := c.checkCapabilityRequirements(ctx, reqList)
		if err != nil {
			return fmt.Errorf("RequireLockedResources policy violation: capability check error: %w", err)
		}
		for _, res := range results {
			if !res.Available {
				return fmt.Errorf("RequireLockedResources policy violation: capability %q probe failed: %s", res.Scope, res.Reason)
			}
		}
	}
	return nil
}

func (c *Coordinator) drainAsyncTasks() {
	if c == nil {
		return
	}
	c.asyncTasksWg.Wait()
}

func (c *Coordinator) sharedMemoryService() SharedMemoryService {
	if c == nil || c.contextRepo == nil {
		return nil
	}
	if c.sharedMemorySvc != nil {
		return c.sharedMemorySvc
	}
	c.sharedMemorySvc = NewSharedMemoryService(c.contextRepo)
	return c.sharedMemorySvc
}
