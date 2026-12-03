package team

import (
	"context"
	"fmt"
	"strings"

	"github.com/kjelly/hufu/internal/agent"
)

type SideEffectClass string

const (
	SideEffectNone               SideEffectClass = "none"
	SideEffectBrowserInteraction SideEffectClass = "browser_interaction"
	SideEffectWorkspaceWrite     SideEffectClass = "workspace_write"
	SideEffectExternalWrite      SideEffectClass = "external_write"
	SideEffectInfraMutation      SideEffectClass = "infra_mutation"
	SideEffectCredential         SideEffectClass = "credential_mutation"
	SideEffectUnknown            SideEffectClass = "unknown"
)

func readOnlyProjectSideEffect(class SideEffectClass) bool {
	return class == SideEffectNone || class == SideEffectBrowserInteraction
}

func nonReplayableSideEffect(class SideEffectClass) bool {
	switch class {
	case SideEffectBrowserInteraction, SideEffectExternalWrite, SideEffectInfraMutation, SideEffectCredential, SideEffectUnknown:
		return true
	default:
		return false
	}
}

type RecoveryPolicy string

const (
	RecoveryRetry     RecoveryPolicy = "retry"
	RecoveryReconcile RecoveryPolicy = "reconcile"
	RecoveryManual    RecoveryPolicy = "manual"
	RecoveryNever     RecoveryPolicy = "never"
)

type ToolRecoverySpec struct {
	RetrySafe      bool   `json:"retry_safe,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	ReconcileTool  string `json:"reconcile_tool,omitempty"`
	CompensateTool string `json:"compensate_tool,omitempty"`
}

const (
	RecoveryStateNotStarted = "not_started"
	RecoveryStateComplete   = "complete"
	RecoveryStatePartial    = "partial"
	RecoveryStateUnknown    = "unknown"
)

type RecoveryResolution string

const (
	ResolutionNotStarted RecoveryResolution = RecoveryStateNotStarted
	ResolutionComplete   RecoveryResolution = RecoveryStateComplete
	ResolutionPartial    RecoveryResolution = RecoveryStatePartial
	ResolutionUnknown    RecoveryResolution = RecoveryStateUnknown
)

type ReconcileSource string

const (
	ReconcileSourceVerifySpec    ReconcileSource = "verify_spec"
	ReconcileSourceReconcileTool ReconcileSource = "reconcile_tool"
	ReconcileSourceVerify        ReconcileSource = "verify"
	ReconcileSourceTaskOutput    ReconcileSource = "task_output"
	ReconcileSourceNone          ReconcileSource = "none"
)

// ReconcileResult contains only bounded classification evidence. In particular,
// it must never contain a verifier command, output, or error text.
type ReconcileResult struct {
	Resolution RecoveryResolution
	Source     ReconcileSource
	ExitCode   *int
}

func (result ReconcileResult) validate() error {
	switch result.Resolution {
	case ResolutionNotStarted, ResolutionComplete, ResolutionPartial, ResolutionUnknown:
	default:
		return fmt.Errorf("unsupported recovery resolution %q", result.Resolution)
	}
	switch result.Source {
	case ReconcileSourceVerifySpec, ReconcileSourceReconcileTool, ReconcileSourceVerify:
		if result.ExitCode == nil {
			if result.Resolution != ResolutionUnknown {
				return fmt.Errorf("check without an exit code cannot prove a recovery state")
			}
		} else {
			switch *result.ExitCode {
			case ReconcileExitComplete:
				if result.Resolution != ResolutionComplete {
					return fmt.Errorf("recovery exit code and resolution disagree")
				}
			case ReconcileExitNotStarted:
				if result.Resolution != ResolutionNotStarted {
					return fmt.Errorf("recovery exit code and resolution disagree")
				}
			case ReconcileExitPartial:
				if result.Resolution != ResolutionPartial {
					return fmt.Errorf("recovery exit code and resolution disagree")
				}
			default:
				if result.Resolution != ResolutionUnknown {
					return fmt.Errorf("recovery exit code and resolution disagree")
				}
			}
		}
	case ReconcileSourceTaskOutput:
		if result.Resolution != ResolutionComplete || result.ExitCode != nil {
			return fmt.Errorf("task output may only prove low-risk completion")
		}
	case ReconcileSourceNone:
		if result.Resolution != ResolutionUnknown || result.ExitCode != nil {
			return fmt.Errorf("absent evidence may only yield unknown")
		}
	default:
		return fmt.Errorf("unsupported reconcile source %q", result.Source)
	}
	return nil
}

// Reconcile exit codes used by read-only probe commands to classify the
// state of an interrupted task (§11.4–11.5). A reconcile/verify tool is
// expected to exit with one of these codes:
//   - 0 (ReconcileExitComplete):   the operation finished successfully
//   - 1 (ReconcileExitNotStarted): the operation never started
//   - 2 (ReconcileExitPartial):    the operation partially completed
//   - any other code:              state cannot be determined (unknown)
const (
	ReconcileExitComplete   = 0
	ReconcileExitNotStarted = 1
	ReconcileExitPartial    = 2
)

// highRiskTools are tools capable of mutating external infrastructure or
// escalating privileges; their presence on an agent implies the most
// conservative side-effect class.
var highRiskTools = map[string]SideEffectClass{
	"sudo": SideEffectInfraMutation, // privilege escalation / infra-level ops
}

// externalTools touch systems outside the local workspace (remote hosts,
// external APIs); their presence implies external_write unless a higher
// risk tool is also present.
var externalTools = map[string]bool{
	"ssh": true, // remote host operations
}

// writeTools can mutate the local workspace; their presence implies
// workspace_write unless a higher risk tool is also present.
var writeTools = map[string]bool{
	"memory_save":   true,
	"stm_write":     true,
	"ltm_update":    true,
	"bash":          true,
	"golang":        true,
	"write":         true,
	"edit":          true,
	"multiedit":     true,
	"download":      true,
	"fetch":         true,
	"agentic_fetch": true,
}

// InferSideEffectClass derives a conservative side-effect classification from
// an agent's comma-separated tool list (§11.2). The highest-risk tool present
// determines the class:
//
//	sudo              → infra_mutation
//	ssh               → external_write
//	bash/golang/      → workspace_write
//	write/edit/...
//	(read-only only)  → none
//	(empty)           → none
//
// This is a heuristic default only; an explicit side_effect declared on the
// task (TaskDef) or the agent (.md frontmatter) always takes precedence.
func InferSideEffectClass(tools string) SideEffectClass {
	if tools == "" || tools == "all" {
		// "all" grants every tool including sudo/ssh — be conservative.
		if tools == "all" {
			return SideEffectInfraMutation
		}
		return SideEffectNone
	}
	hasExternal := false
	hasWrite := false
	for _, t := range strings.Split(tools, ",") {
		name := strings.TrimSpace(t)
		if class, ok := highRiskTools[name]; ok {
			return class
		}
		if externalTools[name] {
			hasExternal = true
		}
		if writeTools[name] {
			hasWrite = true
		}
	}
	if hasExternal {
		return SideEffectExternalWrite
	}
	if hasWrite {
		return SideEffectWorkspaceWrite
	}
	return SideEffectNone
}

// DefaultRecoveryPolicy derives the default recovery policy based on SideEffectClass
// and whether unattended mode is active (§11.2 - §11.3 & strict doc §15).
func DefaultRecoveryPolicy(class SideEffectClass, isUnattended bool) RecoveryPolicy {
	switch class {
	case SideEffectNone, SideEffectWorkspaceWrite:
		return RecoveryRetry
	case SideEffectExternalWrite:
		if isUnattended {
			return RecoveryManual
		}
		return RecoveryReconcile
	case SideEffectInfraMutation:
		return RecoveryManual
	case SideEffectBrowserInteraction, SideEffectCredential, SideEffectUnknown:
		return RecoveryManual
	default:
		// Backward compatibility: unspecified/empty side effect maintains existing behavior (retry).
		return RecoveryRetry
	}
}

// ResolveRecoveryPolicy returns the explicit policy if provided, otherwise infers
// the default recovery policy from the side-effect class and execution profile.
func ResolveRecoveryPolicy(explicit RecoveryPolicy, class SideEffectClass, isUnattended bool, profile ...ExecutionProfile) RecoveryPolicy {
	if explicit != "" {
		return explicit
	}
	defaultPol := DefaultRecoveryPolicy(class, isUnattended)
	if defaultPol == RecoveryManual {
		return RecoveryManual
	}
	if len(profile) > 0 && profile[0].DefaultRecoveryPolicy != "" {
		return profile[0].DefaultRecoveryPolicy
	}
	return defaultPol
}

// reconcileInterruptedTask executes the read-only reconciliation flow for a task (§11.4, §15.2):
// 1. inspect unfinished operation & side-effect class
// 2. run read-only reconcile tool or verify command if available
// 3. classify state: complete, not_started, partial, unknown
func (c *Coordinator) reconcileInterruptedTask(ctx context.Context, it *TodoItem) ReconcileResult {
	if checks, _, err := c.activeRunInputChecks(); err != nil || len(checks) != 0 {
		return ReconcileResult{Resolution: ResolutionUnknown, Source: ReconcileSourceNone}
	}
	if it.VerifySpec != nil {
		res, err := c.verifyTaskDeliverableWithSpec(ctx, nil, taskDefFromTodoItem(it), nil)
		return recoveryStateFromVerification(ReconcileSourceVerifySpec, res, err)
	}
	reconcileCmd := it.ReconcileTool
	source := ReconcileSourceReconcileTool
	if reconcileCmd == "" {
		reconcileCmd = it.Verify
		source = ReconcileSourceVerify
	}

	if reconcileCmd != "" {
		res, err := c.verifyTaskDeliverable(ctx, nil, reconcileCmd)
		return recoveryStateFromVerification(source, res, err)
	}

	if !nonReplayableSideEffect(it.SideEffect) && strings.TrimSpace(it.Output) != "" {
		return ReconcileResult{Resolution: ResolutionComplete, Source: ReconcileSourceTaskOutput}
	}

	return ReconcileResult{Resolution: ResolutionUnknown, Source: ReconcileSourceNone}
}

func recoveryStateFromVerification(source ReconcileSource, res *VerificationResult, err error) ReconcileResult {
	result := ReconcileResult{Resolution: ResolutionUnknown, Source: source}
	if res == nil || res.TimedOut || res.ExitCode < 0 || err != nil && res.ExitCode == 0 {
		return result
	}
	code := res.ExitCode
	result.ExitCode = &code
	switch code {
	case ReconcileExitComplete:
		result.Resolution = ResolutionComplete
	case ReconcileExitNotStarted:
		result.Resolution = ResolutionNotStarted
	case ReconcileExitPartial:
		result.Resolution = ResolutionPartial
	}
	return result
}

// recordReconcileObservation writes bounded evidence before the checkpoint or
// status transition. A failed append must not permit the transition to proceed.
func (c *Coordinator) recordReconcileObservation(actor string, item *TodoItem, result ReconcileResult) error {
	if err := result.validate(); err != nil {
		return err
	}
	attempt := reconcileAttempt(item)
	payload := map[string]any{
		"decision":         "reconcile_observed",
		"recovery_state":   string(result.Resolution),
		"reconcile_source": string(result.Source),
		"attempt":          attempt,
	}
	if result.ExitCode != nil {
		payload["reconcile_exit_code"] = *result.ExitCode
	}
	return c.emitEvent("recovery_decision", actor, item.ID, payload)
}

func reconcileAttempt(item *TodoItem) int {
	if item == nil {
		return 0
	}
	attempt := item.Retries + 1
	for _, receipt := range item.ExecutionReceipts {
		attempt = max(attempt, receipt.Attempt)
	}
	if item.ExecutionReceipt != nil {
		attempt = max(attempt, item.ExecutionReceipt.Attempt)
	}
	return attempt
}

// resolveTaskRecovery applies the 3-tier side-effect / recovery precedence
// (§11.2) for a task being dispatched by the coordinator:
//
//  1. task-level explicit (TaskDef fields) — highest priority
//  2. agent-level default (agent .md frontmatter: SideEffect/Recovery/ReconcileTool)
//  3. tool-inferred heuristic (InferSideEffectClass) — lowest, only for SideEffect
//
// A nil agentDef (unknown agent, already rejected by validation) yields the
// task-level values unchanged (empty → SideEffectNone → retry), preserving
// backward compatibility.
func resolveTaskRecovery(def *agent.AgentDef, t TaskDef) (SideEffectClass, RecoveryPolicy, string) {
	sideEffect := t.SideEffect
	recovery := t.Recovery
	reconcileTool := t.ReconcileTool
	if sideEffect == "" && structuredStepsContainEffect(t.Execution.Steps, ExecutionEffectMutate) {
		// A declared mutation is stronger evidence than an agent-wide default.
		// Conservatively serialize it even when the planner omitted side_effect.
		sideEffect = SideEffectExternalWrite
	} else if sideEffect == "" && structuredStepsContainEffect(t.Execution.Steps, ExecutionEffectProduce) {
		sideEffect = SideEffectWorkspaceWrite
	}
	if def != nil {
		if sideEffect == "" {
			sideEffect = SideEffectClass(def.SideEffect)
		}
		if sideEffect == "" {
			sideEffect = InferSideEffectClass(def.Tools)
		}
		if recovery == "" {
			recovery = RecoveryPolicy(def.Recovery)
		}
		if reconcileTool == "" {
			reconcileTool = def.ReconcileTool
		}
	}
	return sideEffect, recovery, reconcileTool
}
