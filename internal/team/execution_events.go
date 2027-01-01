package team

// Durable, structured execution telemetry for post-run diagnostics. Events are
// deliberately metadata-only: task output, prompts, tool arguments, and error
// text are not persisted here so reports can be safely shared by default.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/buildinfo"
)

const (
	executionEventsFile         = "execution-events.jsonl"
	executionEventSchemaVersion = 5
)

// ExecutionUsage is the provider-reported LLM usage for a single attempt.
// A zero value means the provider did not report usage.
type ExecutionUsage struct {
	// InputTokens are prompt tokens not served from the provider cache;
	// fantasy subtracts cached tokens for openai-compatible providers.
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
	// ProgressTokens is the growth-only token count for this attempt — new
	// context plus generated output, the same accounting attemptBudget
	// already uses (see attempt_budget.go) — for feeding the run-level
	// no-progress budget specifically. TotalTokens sums every step's full
	// resent-conversation usage and is correct for cost/receipt reporting,
	// but summed across steps it double- and triple-counts the same resent
	// history and grows roughly quadratically with an attempt's step count;
	// recordExecutionEvent prefers this field for recordReliabilityUsage so
	// one long, legitimate task cannot look identical to unproven thrash.
	// Zero means "not computed for this call site" and TotalTokens is used
	// as the fallback, matching the pre-existing behavior.
	ProgressTokens int `json:"progress_tokens,omitempty"`
	// CacheReadTokens and CacheCreationTokens are provider prompt-cache
	// reads and writes. They are additive and omitted when zero, so events
	// from providers without cache reporting keep their existing shape.
	CacheReadTokens     int `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
}

// PromptTokens is every prompt token the provider processed: uncached input
// plus cache reads plus cache writes.
func (u ExecutionUsage) PromptTokens() int {
	return u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens
}

// ExecutionEvent records one attempt lifecycle transition. TaskID and Attempt
// identify the unit of work; RunID separates successive invocations that share
// a workspace.
type ExecutionEvent struct {
	HufuBuild            *buildinfo.Info `json:"hufu_build,omitempty"`
	Version              int             `json:"version"`
	Timestamp            string          `json:"timestamp"`
	InvocationID         string          `json:"invocation_id,omitempty"`
	RunID                string          `json:"run_id"`
	Team                 string          `json:"team"`
	TaskID               string          `json:"task_id"`
	Agent                string          `json:"agent"`
	Attempt              int             `json:"attempt"`
	Status               string          `json:"status"`
	Model                string          `json:"model,omitempty"`
	ExecutionTarget      string          `json:"execution_target,omitempty"`
	Backend              string          `json:"backend,omitempty"`
	BackendKind          string          `json:"backend_kind,omitempty"`
	TaskType             string          `json:"task_type,omitempty"`
	Skills               []string        `json:"skills,omitempty"`
	TeamRevision         string          `json:"team_revision,omitempty"`
	DurationMS           int64           `json:"duration_ms,omitempty"`
	Usage                ExecutionUsage  `json:"usage"`
	Outcome              RunOutcome      `json:"outcome,omitempty"`
	StopReason           StopReason      `json:"stop_reason,omitempty"`
	AcceptanceState      AcceptanceState `json:"acceptance_state,omitempty"`
	EvidenceManifestHash string          `json:"evidence_manifest_hash,omitempty"`
	RepairAttempts       int             `json:"repair_attempts,omitempty"`
	DecisionChain        []string        `json:"decision_chain,omitempty"`
	PlanRevision         string          `json:"plan_revision,omitempty"`
	ContractID           string          `json:"contract_id,omitempty"`
	ContractHash         string          `json:"contract_hash,omitempty"`
	ContractRevision     int             `json:"contract_revision,omitempty"`
	RepairCost           RepairCost      `json:"repair_cost,omitempty"`
	TerminalReason       string          `json:"terminal_reason,omitempty"`
	Phase                Phase           `json:"phase,omitempty"`
	Provider             string          `json:"provider,omitempty"`
	ArtifactRefs         []ArtifactRef   `json:"artifact_refs,omitempty"`
	FailureSignature     string          `json:"failure_signature,omitempty"`
}

// MarshalJSON keeps the provider-era field readable from historical telemetry
// while ensuring every newly written execution-event shadow uses the canonical
// Backend/ExecutionTarget representation only.
func (event ExecutionEvent) MarshalJSON() ([]byte, error) {
	type executionEventWire ExecutionEvent
	wire := executionEventWire(event)
	wire.Provider = ""
	return json.Marshal(wire)
}

// LifecycleEventPayload defines the canonical observability envelope required for all
// run and phase events to guarantee a consistent schema for telemetry.
type LifecycleEventPayload struct {
	ActionDiagnosis  *ActionFailureDiagnosis         `json:"action_diagnosis,omitempty"`
	AcceptanceRetry  *FinalAcceptanceRetryAssessment `json:"acceptance_retry,omitempty"`
	HufuBuild        *buildinfo.Info                 `json:"hufu_build,omitempty"`
	RunID            string                          `json:"run_id,omitempty"`
	Phase            string                          `json:"phase"`
	Agent            string                          `json:"agent"`
	Provider         string                          `json:"provider"`
	Artifacts        []ArtifactRef                   `json:"artifacts"`
	FailureSignature string                          `json:"failure_signature"`

	// Extended fields used for specific events (e.g. run_started, run_finished, reliability_eval)
	Team          string `json:"team,omitempty"`
	SessionResume bool   `json:"session_resume,omitempty"`
	// TeamRevision hashes the team and agent definitions a run started with
	// (teamDefinitionRevision). run_started carries it for telemetry.
	TeamRevision                  string                       `json:"team_revision,omitempty"`
	ReportSectionPins             []RunReportSection           `json:"report_section_pins,omitempty"`
	ReportSections                []RunReportSection           `json:"report_sections,omitempty"`
	Outcome                       RunOutcome                   `json:"outcome"`
	GoalSatisfied                 bool                         `json:"goal_satisfied"`
	GoalMode                      GoalMode                     `json:"goal_mode,omitempty"`
	StopReason                    StopReason                   `json:"stop_reason,omitempty"`
	ExitCode                      int                          `json:"exit_code,omitempty"`
	Reason                        string                       `json:"reason,omitempty"`
	Warnings                      []string                     `json:"warnings,omitempty"`
	Response                      string                       `json:"response,omitempty"`
	UnresolvedTasks               []TaskReference              `json:"unresolved_tasks,omitempty"`
	CompletedReview               bool                         `json:"completed_review,omitempty"`
	FindingsPresent               bool                         `json:"findings_present,omitempty"`
	FixedAndVerified              bool                         `json:"fixed_and_verified,omitempty"`
	AcceptanceAdvisory            bool                         `json:"acceptance_advisory,omitempty"`
	AcceptanceState               AcceptanceState              `json:"acceptance_state,omitempty"`
	AcceptancePassed              bool                         `json:"acceptance_passed,omitempty"`
	Acceptance                    *AcceptanceResult            `json:"acceptance,omitempty"`
	Worksets                      []WorksetGroupState          `json:"worksets,omitempty"`
	Stats                         *RunStats                    `json:"stats,omitempty"`
	Metrics                       *RunMetrics                  `json:"metrics,omitempty"`
	Telemetry                     *RunTelemetry                `json:"telemetry,omitempty"`
	EvidenceManifest              *EvidenceManifest            `json:"evidence_manifest,omitempty"`
	RunInputs                     *RunInputSnapshot            `json:"run_inputs,omitempty"`
	RunInputOriginRunID           string                       `json:"run_input_origin_run_id,omitempty"`
	InputBoundAssertions          []InputBoundAssertionSummary `json:"input_bound_assertions,omitempty"`
	ReliabilityMetrics            *ReliabilityEvalMetrics      `json:"reliability_metrics,omitempty"`
	ProductionObservation         *ReliabilityObservation      `json:"production_observation,omitempty"`
	ActionID                      string                       `json:"action_id,omitempty"`
	Capability                    string                       `json:"capability,omitempty"`
	ToolName                      string                       `json:"tool_name,omitempty"`
	ActionStatus                  string                       `json:"action_status,omitempty"`
	RunInputSnapshotID            string                       `json:"run_input_snapshot_id,omitempty"`
	RunInputSnapshotHash          string                       `json:"run_input_snapshot_hash,omitempty"`
	MaterializedActionPayloadHash string                       `json:"materialized_action_payload_hash,omitempty"`
	BoundInputs                   map[string]string            `json:"bound_inputs,omitempty"`
	RuntimeOutputsHash            string                       `json:"runtime_outputs_hash,omitempty"`
	RuntimeMediaHash              string                       `json:"runtime_media_hash,omitempty"`
	CatalogRuntimeFields
}

func newExecutionRunID() string {
	return newRuntimeIdentity("run")
}

// NewInvocationID returns the operator-visible identity for one top-level CLI
// execution. Every durable run created by that command carries this parent ID.
func NewInvocationID() string {
	return newRuntimeIdentity("inv")
}

func newRuntimeIdentity(prefix string) string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s-%s", prefix, time.Now().UTC().Format("20060102T150405.000000000Z"), hex.EncodeToString(buf))
}

func usageFromSteps(steps []fantasy.StepResult) ExecutionUsage {
	var usage ExecutionUsage
	for _, step := range steps {
		usage.InputTokens += int(step.Usage.InputTokens)
		usage.OutputTokens += int(step.Usage.OutputTokens)
		usage.CacheReadTokens += int(step.Usage.CacheReadTokens)
		usage.CacheCreationTokens += int(step.Usage.CacheCreationTokens)
		total := step.Usage.TotalTokens
		if total == 0 {
			// Keep reliability accounting aligned with addStepTokens: providers
			// that omit usage still contribute a conservative message-size
			// estimate to the receipt-backed no-progress budget.
			estimatedChars := 0
			for _, message := range step.Messages {
				estimatedChars += messageTextSize(message)
			}
			total = int64(estimatedChars / 4)
		}
		usage.TotalTokens += int(total)
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	return usage
}

// usageWithProgressTokens augments usageFromSteps(steps) with a
// ProgressTokens snapshot from this attempt's live attemptBudget. TotalTokens
// sums every step's full resent-conversation usage, which is correct for
// cost/receipt reporting but, summed across an attempt's steps, charges the
// same resent history once per step; a long attempt's total then grows
// roughly with the square of its step count rather than with the content it
// actually added. attemptTokens already tracks growth-only usage for this
// exact attempt (see attempt_budget.go), so reusing its snapshot here — rather
// than re-deriving a second estimate from steps — keeps the no-progress
// budget's accounting identical to the per-attempt guard's, instead of a
// second, differently-biased implementation of the same idea. A nil
// attemptTokens (guard disabled, MaxTokensPerAttempt <= 0) or a zero
// snapshot leaves TotalTokens as the fallback via recordExecutionEvent.
func usageWithProgressTokens(steps []fantasy.StepResult, attemptTokens *attemptBudget) ExecutionUsage {
	usage := usageFromSteps(steps)
	if used, _ := attemptTokens.snapshot(); used > 0 {
		usage.ProgressTokens = int(used)
	}
	return usage
}

func hasInterruptedRecoveryRun(tracker *TaskTracker) bool {
	if tracker == nil {
		return false
	}
	for _, item := range tracker.TodoList().Items() {
		if item == nil || !isInterruptedStatus(item.Status) {
			continue
		}
		for n := len(item.ExecutionReceipts) - 1; n >= 0; n-- {
			if item.ExecutionReceipts[n].Attempt == item.Retries+1 && strings.TrimSpace(item.ExecutionReceipts[n].RunID) != "" {
				return true
			}
		}
		if item.ExecutionReceipt != nil && item.ExecutionReceipt.Attempt == item.Retries+1 && strings.TrimSpace(item.ExecutionReceipt.RunID) != "" {
			return true
		}
	}
	return false
}

func (c *Coordinator) beginInvocationExecutionRunWithLease(parent context.Context, lease *invocationLease) (context.Context, func()) {
	parent = c.tokenBudgetRoot().runIdle.Context(parent)
	parent = c.withContextQueryPolicy(parent)
	owner := newInvocationOwnerWithLease(c, parent, lease)
	handoff := false
	defer func() {
		if !handoff {
			lease.release()
		}
	}()
	invocationCtx := owner.ctx
	watchdog := c.newInvocationWatchdog(invocationCtx, owner.cancel)
	watchdog.owner = owner
	owner.start()
	c.repairBudget.reset()
	c.coordinatorPolicyRepairsAttempt.Store(0)
	c.teamActionRejections.Store(0)
	c.coordinatorPolicyRepairsSuccess.Store(0)
	c.coordinatorPolicyRepairPending.Store(false)
	c.coordinatorPolicyRepairExhausted.Store(false)
	c.coordinatorToolErrorStreak.Store(0)
	c.coordinatorCallsAfterWorkflowFailure.Store(0)
	c.invocationFailureFinalized.Store(false)
	// A resumed coordinator may hold the previous run's result in memory. It
	// must never leak that completed outcome into this run's run_finished event
	// when the new run stops during acceptance or before finish.
	c.lastRunResultMu.Lock()
	c.lastRunResult = nil
	c.lastRunResultMu.Unlock()
	c.lastEvidenceManifestMu.Lock()
	c.lastEvidenceManifest = nil
	c.lastEvidenceManifestMu.Unlock()
	if c.sessionData != nil {
		c.sessionData.RunResult = nil
		if c.session != nil && c.session.Workspace != "" {
			_ = SaveSession(c.session.Workspace, c.sessionData)
		}
	}
	c.metricsMu.Lock()
	c.antiThrashing.reset()
	c.tokensSinceCriterionProgress = 0
	c.turnsSinceCriterionProgress = 0
	c.tasksSinceCriterionProgress = 0
	c.noProgressReplanTripped = false
	c.noProgressStopTripped = false
	c.reliabilityUsageByAttempt = make(map[string]int)
	c.metricsMu.Unlock()
	// Coordinator execution attempts are scoped to the public invocation. The
	// run ID still separates invocations durably; resetting this turn counter
	// keeps the attempt identity meaningful and monotonic within each run.
	c.executionAttemptSeq.Store(0)
	c.rebuildAntiThrashingState()
	runID := newExecutionRunID()
	c.executionRunHistoryMu.Lock()
	c.executionRunHistory = append(c.executionRunHistory, runID)
	c.executionRunHistoryMu.Unlock()
	teamRevision := ""
	if c.session != nil {
		teamRevision = teamDefinitionRevision(c.session.Dir)
	}

	semanticBaseline, _ := c.SemanticRetrievalStatus()
	c.executionEventsMu.Lock()
	c.executionRunID = runID
	if c.taskTracker != nil {
		// The restored TodoList run identity belongs to interrupted task
		// occurrences. Do not replace it before ResumeInterruptedTasks has had
		// the opportunity to resolve and call DecisionEngine.Resume. Fresh and
		// already-terminal task lists have no recovery identity to preserve.
		if !hasInterruptedRecoveryRun(c.taskTracker) {
			c.taskTracker.TodoList().SetRunID(runID)
		}
	}
	c.executionEventsMu.Unlock()
	c.terminalLifecycleMu.Lock()
	c.terminalLifecycleRunID = runID
	c.terminalLifecycleState = terminalLifecycleOpen
	c.terminalLifecycleCandidate = nil
	c.terminalLifecycleSnapshot = nil
	c.terminalReportSections = nil
	c.terminalLifecycleDone = make(chan struct{})
	c.terminalLifecyclePrepareDone = make(chan struct{})
	c.terminalLifecyclePrepared = false
	c.terminalLifecycleErr = nil
	c.terminalLifecycleWaitTimedOut = false
	c.terminalLifecycleMu.Unlock()
	c.resetDecisionTerminalInvocation(runID)

	c.initEventStore()
	// The compatibility scanner runs before runtime dispatch and never writes.
	// Only after initEventStore has bound this invocation to a run and branch do
	// we append its metadata-only observation. A failure is deliberately not an
	// admission failure: tasks remain runnable and the dual-write counter makes
	// the local telemetry gap observable.
	c.flushExecutionCompatibilityObservation(invocationCtx)

	teamName := ""
	if c.session != nil {
		teamName = c.session.Config.Name
	}
	runStartedDurable := c.eventStore != nil
	if err := c.emitEvent("run_started", "coordinator", "", LifecycleEventPayload{
		SessionResume: c.operationRunResume(invocationCtx),
		Team:          teamName, TeamRevision: teamRevision, HufuBuild: new(buildinfo.Current()),
		ReportSectionPins: c.pinRunReportSections(),
	}); err == nil && runStartedDurable {
		c.clearSupersededPendingWrapUp(runID)
	}

	if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
		c.persistRuntimeContextSnapshot(c.phaseWorkflow.State())
	}

	// Admit the stall watchdog only after the run identity, durable event store,
	// logger, run_started event, and startup snapshot are initialized. The
	// parent watcher above remains active throughout startup so cancellation can
	// still abort and reap the provider boundary immediately.
	watchdog.touch()
	c.setInvocationWatchdog(watchdog)
	watchdog.start()

	handoff = true
	return invocationCtx, func() {
		defer lease.release()
		// End the watchdog first and join it. Provider/process/IPC owners are
		// then stopped before terminal shadow projections are exported,
		// preventing late stall/error events from racing durable finalization.
		if err := owner.close(); err != nil {
			log.Printf("warning: stop provider hard-abort boundary: %v", err)
		}
		watchdog.wait()
		c.invocationWatchdog.CompareAndSwap(watchdog, nil)
		c.drainAsyncTasks()
		// The defer is only a last owner handoff. It must not assemble a partial
		// payload, patch evidence, or publish a compatibility projection. The
		// canonical finalizer owns the complete immutable snapshot; if it cannot
		// finish within this bounded handoff, it records recovery-required and
		// leaves terminal projections untouched.
		c.terminalLifecycleMu.Lock()
		terminalActive := c.terminalLifecycleRunID != ""
		terminalState := c.terminalLifecycleState
		c.terminalLifecycleMu.Unlock()
		if terminalActive && terminalState != terminalLifecycleCommitted && terminalState != terminalLifecycleRecoveryRequired {
			result := c.LastRunResult()
			if result == nil {
				c.markTerminalRecovery("invocation ended without a terminal result")
			} else {
				finalizeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				final := c.requestTerminalResult(finalizeCtx, TerminalEntryCoordinatorEOF, "deferred_completion", false, result, result.Acceptance)
				cancel()
				if final == nil || !c.TerminalLifecycleConfirmed() {
					c.markTerminalRecovery("deferred terminal finalization did not confirm run_finished")
				}
			}
		}
		c.finishSemanticRun(runID, semanticBaseline)
		if c.eventStore != nil {
			// Snapshot the per-run deprecated-aggregate before closing the
			// event store and clearing the active run ID. The deferred
			// close runs after every Run / Continue / DryRun / RunDirectAgent
			// path, so this is the only point where the per-run counts can
			// be captured for the post-run --report output (HF-MEM5-007
			// post-run visibility: --report must show the just-completed
			// run's counts, not always an empty table).
			if c.TerminalLifecycleConfirmed() {
				c.captureCompletedRunDeprecatedReport()
			}
			_ = c.eventStore.Close()
			c.eventStore = nil
		}
		c.executionEventsMu.Lock()
		if c.executionRunID == runID {
			c.executionRunID = ""
		}
		c.executionEventsMu.Unlock()
		// The invocation is no longer active once all terminal projections
		// have completed. Clearing the active marker keeps
		// later compatibility callers from being mistaken for a second active
		// terminal owner while preserving the confirmed result in memory/session.
		c.terminalLifecycleMu.Lock()
		if c.terminalLifecycleState == terminalLifecycleCommitted {
			c.terminalLifecycleRunID = ""
			c.terminalLifecycleState = terminalLifecycleOpen
			c.terminalLifecycleCandidate = nil
			c.terminalLifecycleSnapshot = nil
			c.terminalLifecyclePrepared = false
			c.terminalLifecycleErr = nil
			c.terminalLifecycleWaitTimedOut = false
		}
		c.terminalLifecycleMu.Unlock()
	}
}

func (c *Coordinator) clearSupersededPendingWrapUp(runID string) {
	if c == nil || strings.TrimSpace(runID) == "" {
		return
	}
	changed := false
	_ = c.mutateSessionData(func(sd *SessionData) error {
		if sd.PendingWrapUp != nil && sd.PendingWrapUp.RunID != "" && sd.PendingWrapUp.RunID != runID {
			sd.PendingWrapUp = nil
			changed = true
		}
		return nil
	})
	if changed {
		_ = c.persistSession("persist superseded pending wrap-up")
	}
}

// beginPublicInvocationExecutionRun admits the invocation before any of the
// mutable run lifecycle is initialized. The lease remains held until the
// returned cleanup function has completed all terminal and persistence work.
func (c *Coordinator) beginPublicInvocationExecutionRun(parent context.Context) (context.Context, func(), error) {
	return c.beginAdmittedPublicInvocation(parent, nil)
}

// Admission runs under the invocation lease before any mutable lifecycle state.
func (c *Coordinator) beginAdmittedPublicInvocation(parent context.Context, admit func() error) (context.Context, func(), error) {
	lease, err := c.acquireInvocationLease(parent)
	if err != nil {
		return nil, nil, err
	}
	if admit != nil {
		if err := admit(); err != nil {
			lease.release()
			return nil, nil, err
		}
	}
	parent = c.withOperationMode(parent)
	if err := c.checkOperationRestore(parent); err != nil {
		lease.release()
		return nil, nil, err
	}
	binding, err := claimInvocationBinding(parent)
	if err != nil {
		lease.release()
		return nil, nil, err
	}
	if binding != nil && c.currentInvocationID() == "" {
		c.SetInvocationID(NewInvocationID())
	}
	ctx, end := c.beginInvocationExecutionRunWithLease(parent, lease)
	ctx, err = c.bindOperationAuthorization(ctx)
	if err != nil {
		if binding != nil {
			binding.state.Store(3)
		}
		c.finalizePublicInvocationFailure(err)
		end()
		return nil, nil, err
	}
	if binding != nil {
		if err := c.commitInvocationBinding(ctx, binding); err != nil {
			binding.state.Store(3)
			c.finalizePublicInvocationFailure(err)
			end()
			return nil, nil, err
		}
		return ctx, func() {
			binding.state.Store(3)
			end()
		}, nil
	}
	return ctx, end, nil
}

func (c *Coordinator) beginInvocationExecutionRun(parent context.Context) (context.Context, func()) {
	lease, err := c.acquireInvocationLease(parent)
	if err != nil {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithCancelCause(parent)
		cancel(err)
		return ctx, func() { cancel(nil) }
	}
	return c.beginInvocationExecutionRunWithLease(parent, lease)
}

// beginExecutionRun preserves the internal test/helper seam for callers that
// only need the durable run lifecycle. Public invocation paths use
// beginInvocationExecutionRun so their provider context is watchdog-owned.
func (c *Coordinator) beginExecutionRun() func() {
	_, end := c.beginInvocationExecutionRun(context.Background())
	return end
}

func (c *Coordinator) persistRuntimeContextSnapshot(phase Phase) {
	if c == nil || c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() || c.session == nil {
		return
	}
	c.executionEventsMu.RLock()
	runID := c.executionRunID
	c.executionEventsMu.RUnlock()
	if runID == "" {
		return
	}
	repositoryRoot := strings.TrimSpace(c.projectDir)
	if repositoryRoot == "" {
		repositoryRoot = strings.TrimSpace(c.session.Dir)
	}
	if repositoryRoot == "" {
		repositoryRoot = c.session.Workspace
	}
	if repositoryRoot == "" {
		repositoryRoot = "."
	}
	ctxObj := c.phaseWorkflow.executionContextAt(phase, repositoryRoot)
	ctxObj.RunID = runID
	ctxData, err := json.MarshalIndent(ctxObj, "", "  ")
	if err == nil {
		receiptsDir := filepath.Join(c.session.Workspace, "runtime", "receipts")
		if err = os.MkdirAll(receiptsDir, 0o755); err == nil {
			err = os.WriteFile(filepath.Join(receiptsDir, runID+"-context.json"), ctxData, 0o644)
		}
	}
	if err != nil {
		log.Printf("warning: runtime context persistence failed: %v", err)
		_ = c.emitEvent("observability_degraded", "coordinator", "", LifecycleEventPayload{
			Phase: string(phase), FailureSignature: fmt.Sprintf("runtime_context_failed: %v", err),
		})
	}
}

func (c *Coordinator) buildRunTelemetry(result *RunResult) RunTelemetry {
	telemetry := RunTelemetry{TerminalReason: string(result.StopReason)}
	if result.EvidenceManifest != nil {
		telemetry.EvidenceManifest = result.EvidenceManifest.ManifestHash
	}
	repairs := result.Metrics.ProtocolRepairsAttempted
	for _, count := range result.Metrics.RepairAttemptsByCriterion {
		repairs += count
	}
	telemetry.RepairCost = RepairCost{
		Attempts:    repairs,
		Tokens:      result.Metrics.TokensSinceCriterionProgress,
		WallClockMS: result.Metrics.TimeSinceCriterionProgressSeconds * 1000,
	}
	if revisions := c.PlanRevisions(); len(revisions) > 0 {
		telemetry.PlanRevision = revisions[len(revisions)-1].ID
	}
	telemetry.DecisionChain = []string{
		"outcome:" + string(result.Outcome),
		"goal_satisfied:" + fmt.Sprint(result.GoalSatisfied),
		"acceptance:" + acceptanceState(result),
		"evidence:" + evidenceState(result),
		"terminal:" + string(result.StopReason),
	}
	for class, count := range result.Metrics.FailuresByClass {
		telemetry.DecisionChain = append(telemetry.DecisionChain, fmt.Sprintf("failure:%s=%d", class, count))
	}
	// Step exhaustion is reported alongside the failure classes it hides inside.
	// A chain showing failure:protocol=15 alone points at the model; the same
	// chain with budget_exhausted=9 points at the budget.
	if n := result.Metrics.StepBudgetExhaustions; n > 0 {
		telemetry.DecisionChain = append(telemetry.DecisionChain, fmt.Sprintf("budget_exhausted=%d", n))
	}
	sort.Strings(telemetry.DecisionChain[5:])
	return telemetry
}

func acceptanceState(result *RunResult) string {
	if result == nil || result.Acceptance == nil {
		return string(AcceptanceNotConfigured)
	}
	return string(result.Acceptance.EffectiveState())
}

func evidenceState(result *RunResult) string {
	if result != nil && result.EvidenceManifest != nil && result.EvidenceManifest.Status == "accepted" && result.EvidenceManifest.ManifestHash != "" {
		return "complete"
	}
	return "incomplete"
}

// recordAttemptUsage charges an attempt's token usage to the run's
// no-progress budget. It prefers the growth-only progress tokens when the
// attempt reports them, since total usage resends the whole conversation.
// Execution telemetry itself is projected from the canonical task events.
func (c *Coordinator) recordAttemptUsage(taskID string, attempt int, usage ExecutionUsage) {
	if progressTokens := usage.ProgressTokens; progressTokens > 0 {
		c.recordReliabilityUsage(taskID, attempt, progressTokens)
	} else if usage.TotalTokens > 0 {
		c.recordReliabilityUsage(taskID, attempt, usage.TotalTokens)
	}
}

// teamDefinitionRevision hashes only team configuration and agent definition
// files. It provides a stable, metadata-only revision for telemetry even when
// the team directory is not inside a Git worktree.
func teamDefinitionRevision(teamDir string) string {
	entries, err := os.ReadDir(teamDir)
	if err != nil {
		return ""
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == "team.yaml" || name == "team.yml" || strings.HasSuffix(name, ".md") {
			files = append(files, name)
		}
	}
	sort.Strings(files)
	hash := sha256.New()
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(teamDir, name))
		if err != nil {
			continue
		}
		_, _ = hash.Write([]byte(name))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write(data)
		_, _ = hash.Write([]byte{0})
	}
	if len(files) == 0 {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}
