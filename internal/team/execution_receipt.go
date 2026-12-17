package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kjelly/hufu/internal/execution"
)

// RepairFailureReason classifies why a protocol repair attempt failed (§7).
//
// The sub-reason drives the next-step disposition per §7's table:
//
//   - no_tool_call       — repair turn did not call submit_result;
//     keep provisional result, reconcile_only.
//   - invalid_schema     — submit_result was called but the arguments did
//     not satisfy the result schema; a second schema-only repair is allowed.
//   - progress_not_final — the submitted result is a progress update
//     (status partial/failed/blocked) rather than a final outcome; the
//     task is reclassified as FailureExecution, not a protocol failure.
//   - no_evidence        — the worker left neither output text nor a
//     submit_result call, and the repair turn could only submit
//     completed_with_gaps; like progress_not_final the task is reclassified
//     as FailureExecution.
type RepairFailureReason string

const (
	RepairFailureNoToolCall       RepairFailureReason = "no_tool_call"
	RepairFailureResultMissing    RepairFailureReason = "result_missing"
	RepairFailureInvalidSchema    RepairFailureReason = "invalid_schema"
	RepairFailureProgressNotFinal RepairFailureReason = "progress_not_final"
	RepairFailureNoEvidence       RepairFailureReason = "no_evidence"
	// These rejections stop formatting retries; they never authorize worker replay.
	RepairFailureSource   RepairFailureReason = "source_invalid"
	RepairFailureContract RepairFailureReason = "contract_rejected"
	RepairFailureCommit   RepairFailureReason = "commit_failed"
	RepairFailureAction   RepairFailureReason = "action_failed"
)

// ReclassifiesAsExecution reports whether the reason turns the protocol
// failure into an execution failure, which is retried rather than counted as
// a protocol repair.
func (r RepairFailureReason) ReclassifiesAsExecution() bool {
	return r == RepairFailureProgressNotFinal || r == RepairFailureNoEvidence
}

// IsProtocolRepairFailure reports whether reason is one of the §7 repair
// failure sub-reasons. progress_not_final is excluded because it is
// reclassified as FailureExecution and must not count toward protocol repair
// statistics (§7).
func (r RepairFailureReason) IsProtocolRepairFailure() bool {
	return r == RepairFailureNoToolCall || r == RepairFailureResultMissing || r == RepairFailureInvalidSchema || r == RepairFailureSource || r == RepairFailureContract || r == RepairFailureCommit
}

// RepairAttemptProvenance records one result-only repair turn. Keeping each
// turn preserves the distinction between an initial schema failure and a
// second schema-only repair outcome in the durable receipt.
type RepairAttemptProvenance struct {
	EmptyOutputLimit bool   `json:"empty_output_limit,omitempty"`
	RetryDecision    string `json:"retry_decision,omitempty"`
	FallbackReserved bool   `json:"fallback_reserved,omitempty"`
	Attempt          int    `json:"attempt"`
	// InvocationRunID identifies the public invocation that performed this
	// repair. Receipt.RunID intentionally remains the original task occurrence
	// identity, which may belong to an earlier run during resume.
	InvocationRunID                string                      `json:"invocation_run_id,omitempty"`
	Model                          string                      `json:"model,omitempty"`
	Success                        bool                        `json:"success"`
	Prompt                         string                      `json:"prompt,omitempty"`
	SubmittedResult                *TaskResult                 `json:"submitted_result,omitempty"`
	FailureReason                  RepairFailureReason         `json:"failure_reason,omitempty"`
	SubmissionReceiptID            string                      `json:"submission_receipt_id,omitempty"`
	Generation                     RepairGenerationDiagnostic  `json:"generation,omitzero"`
	InterruptedResultNormalization ResultNormalizationEvidence `json:"interrupted_result_normalization,omitzero"`
	// Error preserves the bounded validation/preparation diagnostic that
	// caused this repair turn to fail. Schema-only retries consume this exact
	// runtime-owned message instead of asking the model to guess which field
	// violated the active result contract.
	Error string `json:"error,omitempty"`
}

// submissionRejectionEvidence is the bounded, scoped step projection saved
// before terminalization. The step registry may be empty after a restart.
type submissionRejectionEvidence struct {
	ReceiptID string `json:"receipt_id"`
	StepID    string `json:"step_id"`
	ExitCode  int    `json:"exit_code"`
	Stderr    string `json:"stderr,omitempty"`
}

// RepairProvenance records details of protocol repair attempts.
type RepairProvenance struct {
	// Local completion of persisted bytes does not consume another model turn.
	PreparedCandidateSHA256   string                    `json:"prepared_candidate_sha256,omitempty"`
	Attempted                 bool                      `json:"attempted"`
	Success                   bool                      `json:"success"`
	Prompt                    string                    `json:"prompt,omitempty"`
	SubmittedResult           *TaskResult               `json:"submitted_result,omitempty"`
	Error                     string                    `json:"error,omitempty"`
	FailureReason             RepairFailureReason       `json:"failure_reason,omitempty"`
	SubmissionReceiptID       string                    `json:"submission_receipt_id,omitempty"`
	RepairAttempts            int                       `json:"repair_attempts,omitempty"`
	ProviderWorkTurnID        string                    `json:"provider_work_turn_id,omitempty"`
	ProviderWorkTranscriptRef string                    `json:"provider_work_transcript_ref,omitempty"`
	ProviderCorrectionTurnID  string                    `json:"provider_correction_turn_id,omitempty"`
	History                   []RepairAttemptProvenance `json:"history,omitempty"`
	OperatorGrants            []ResultRepairGrant       `json:"operator_grants,omitempty"`

	StoppingSubmission submissionRejectionEvidence `json:"stopping_submission,omitzero"`
}

// StepBudgetUsage records how much of an attempt's step budget was consumed and
// whether the attempt was cut off by it.
//
// Exhaustion is a distinct condition from a protocol violation: the worker was
// truncated, not disobedient. Recording it structurally keeps that distinction
// out of error-text matching (§5.2) and stops step exhaustion from inflating
// failure:protocol, where it is indistinguishable from a model that ignored the
// result contract.
type StepBudgetUsage struct {
	Used      int  `json:"used"`
	Limit     int  `json:"limit"`
	Exhausted bool `json:"exhausted,omitempty"`
}

type ToolExecutionKind string

const (
	ToolExecutionExecuted       ToolExecutionKind = "executed"
	ToolExecutionPolicyDenied   ToolExecutionKind = "policy_denied"
	ToolExecutionSchemaRepair   ToolExecutionKind = "schema_repair"
	ToolExecutionCancelled      ToolExecutionKind = "cancelled"
	ToolExecutionBudgetExceeded ToolExecutionKind = "budget_exhausted"
	ToolExecutionGuardDenied    ToolExecutionKind = "guard_denied"
)

type RetrySafety string

const (
	RetrySafetySafeFreshAttempt RetrySafety = "safe_fresh_attempt"
	RetrySafetyReconcileOnly    RetrySafety = "reconcile_only"
	RetrySafetyNoRetry          RetrySafety = "no_retry"
)

type ResultHandoffState string

const (
	ResultHandoffSubmitted                  ResultHandoffState = "submitted"
	ResultHandoffPromotedFreeText           ResultHandoffState = "promoted_free_text"
	ResultHandoffMissingAfterSafeDenial     ResultHandoffState = "missing_after_safe_denial"
	ResultHandoffMissingAfterPossibleEffect ResultHandoffState = "missing_after_possible_side_effect"
	ResultHandoffBudgetExhausted            ResultHandoffState = "budget_exhausted"
	ResultHandoffCancelled                  ResultHandoffState = "cancelled"
)

// ToolExecutionDisposition records a tool decision that occurred before the
// tool could execute. It keeps a policy denial distinct from a failed command
// whose side effects may need reconciliation.
type ToolExecutionDisposition struct {
	Kind        ToolExecutionKind `json:"kind"`
	Executed    bool              `json:"executed"`
	SideEffect  SideEffectClass   `json:"side_effect"`
	RetrySafety RetrySafety       `json:"retry_safety"`
	ReasonCode  string            `json:"reason_code"`
	ToolName    string            `json:"tool_name"`
	ToolCallID  string            `json:"tool_call_id,omitempty"`
	TodoID      string            `json:"todo_id"`
	RunID       string            `json:"run_id"`
	Attempt     int               `json:"attempt"`
}

// ToolLoopEvidence records the runtime comparison that stopped a tool call.
type ToolLoopEvidence struct {
	ToolName                   string           `json:"tool_name"`
	ArgumentsFingerprint       string           `json:"arguments_fingerprint,omitempty"`
	ProtocolFailureFingerprint string           `json:"protocol_failure_fingerprint,omitempty"`
	TriggerCallID              string           `json:"trigger_call_id"`
	Reason                     string           `json:"reason"`
	Count                      int              `json:"count"`
	Threshold                  int              `json:"threshold"`
	Results                    []ToolLoopResult `json:"results"`
	ResultsOmitted             int              `json:"results_omitted,omitzero"`
}

type ToolLoopResult struct {
	CallID           string    `json:"call_id"`
	FinishedAt       time.Time `json:"finished_at"`
	LogicalTool      string    `json:"logical_tool,omitempty"`
	DescriptorSHA256 string    `json:"descriptor_sha256,omitempty"`
	ReasonCode       string    `json:"reason_code,omitempty"`
}

// Clone returns a detached copy of the recorded outcome list.
func (evidence *ToolLoopEvidence) Clone() *ToolLoopEvidence {
	if evidence == nil {
		return nil
	}
	cloned := *evidence
	cloned.Results = slices.Clone(evidence.Results)
	return &cloned
}

func (receipt *ExecutionReceipt) setToolLoopEvidence(err error) {
	loop, ok := errors.AsType[*toolLoopError](err)
	if !ok || loop.evidence == nil {
		return
	}
	receipt.ToolLoop = loop.evidence.Clone()
}

type ToolInvocationReceipt struct {
	GatewayTool      string `json:"gateway_tool,omitempty"`
	LogicalTool      string `json:"logical_tool"`
	ToolCallID       string `json:"tool_call_id,omitempty"`
	DescriptorSHA256 string `json:"descriptor_sha256,omitempty"`
	Outcome          string `json:"outcome"`
	ReasonCode       string `json:"reason_code,omitempty"`
	Truncated        bool   `json:"truncated,omitempty"`
	OriginalBytes    int    `json:"original_bytes,omitempty"`
}

// ExecutionReceipt represents the execution provenance and metadata for a single task run attempt.
type ExecutionReceipt struct {
	// WorksetRetryPause carries the spent worker retry budget across a
	// budget-stopped dispatch. Ordinary interruption and quota waits do
	// not consume this budget.
	WorksetRetryPause WorksetRetryPause `json:"workset_retry_pause,omitzero"`
	ToolLoop          *ToolLoopEvidence `json:"tool_loop,omitempty"`
	// WorkStopReason distinguishes stopped work from normal return. Collection
	// keeps the original work receipt (including its exit code) in its sealed
	// work artifact; ExitCode here records the final attempt after collection.
	WorkStopReason                  string            `json:"work_stop_reason,omitempty"`
	MediaInputDigest                string            `json:"media_input_digest,omitempty"`
	RunID                           string            `json:"run_id"`
	TaskID                          string            `json:"task_id"`
	Attempt                         int               `json:"attempt"`
	RunInputSnapshotID              string            `json:"run_input_snapshot_id,omitempty"`
	RunInputSnapshotHash            string            `json:"run_input_snapshot_hash,omitempty"`
	InputCheckoutFingerprint        string            `json:"input_checkout_fingerprint,omitempty"`
	InputCheckoutInitialFingerprint string            `json:"input_checkout_initial_fingerprint,omitempty"`
	InputCheckoutHasVisibleChange   bool              `json:"input_checkout_has_visible_change,omitempty"`
	InputCheckoutEvidenceDigest     string            `json:"input_checkout_evidence_digest,omitempty"`
	InputCheckoutAddedPaths         []string          `json:"input_checkout_added_paths,omitempty"`
	MaterializedActionPayloadHash   string            `json:"materialized_action_payload_hash,omitempty"`
	BoundInputs                     map[string]string `json:"bound_inputs,omitempty"`
	ActionInvocationID              string            `json:"action_invocation_id,omitempty"`
	RuntimeOutputsHash              string            `json:"runtime_outputs_hash,omitempty"`
	RuntimeMediaHash                string            `json:"runtime_media_hash,omitempty"`
	CatalogRuntimeFields
	// OccurrenceAttempt is the occurrence-level attempt number (Retries+1),
	// the same value lifecycle event payloads carry as "attempt". Attempt is
	// the in-dispatch counter, which restarts at 1 for every dispatch.
	OccurrenceAttempt int `json:"occurrence_attempt,omitempty"`
	// Backend is the canonical execution backend admitted for this attempt.
	// SubagentProvider remains a read-compatible legacy field only while the
	// execution-identity sunset is in progress.
	Backend string `json:"backend,omitempty"`
	// ExecutionTarget is the target this attempt actually ran on. When it is
	// set, Backend is derived from it instead of from the Todo's frozen
	// primary target, so an attempt that ran on another admitted candidate
	// is recorded under its own backend.
	ExecutionTarget execution.ExecutionTarget `json:"execution_target,omitzero"`
	// Usage is the attempt's token usage. It is nil for receipts written
	// before usage was recorded, which consumers must show as unknown.
	Usage *ExecutionUsage `json:"usage,omitempty"`
	// Model is the model identifier execution telemetry reports for this
	// attempt (executionModelIDForTarget). The execution-event projection
	// reads it instead of re-resolving the target against a backend registry.
	Model string `json:"model,omitempty"`
	// ResultContract* record the attempt's result contract outcome. They
	// are metadata for projections; the payload value itself is part of the
	// typed result.
	ResultContractID                 string                      `json:"result_contract_id,omitempty"`
	ResultContractSHA256             string                      `json:"result_contract_sha256,omitempty"`
	ResultPayloadSHA256              string                      `json:"result_payload_sha256,omitempty"`
	ResultNormalizerOutputSHA256     string                      `json:"result_normalizer_output_sha256,omitempty"`
	ResultNormalizerOccurrenceSHA256 string                      `json:"result_normalizer_occurrence_sha256,omitempty"`
	ResultWorkDispatchID             string                      `json:"result_work_dispatch_id,omitempty"`
	ResultWorkOccurrenceRevision     int                         `json:"result_work_occurrence_revision,omitempty"`
	InterruptedResultNormalization   ResultNormalizationEvidence `json:"interrupted_result_normalization,omitzero"`
	ResultRawPayloadSHA256           string                      `json:"result_raw_payload_sha256,omitempty"`
	ResultValidation                 ResultValidationState       `json:"result_validation,omitempty"`
	ResultValidationFailures         int                         `json:"result_validation_failures,omitempty"`
	// CandidateIndex is the execution-route candidate this attempt ran on,
	// for a route-bound occurrence. FallbackFrom and FallbackFailureClass
	// name the target and provider failure this attempt fell back from.
	// FallbackDeniedReason records why a provider failure of this attempt
	// did not fall back. None carries a credential.
	CandidateIndex       *int                       `json:"candidate_index,omitempty"`
	FallbackFrom         *execution.ExecutionTarget `json:"fallback_from,omitempty"`
	FallbackFailureClass ProviderFailureClass       `json:"fallback_failure_class,omitempty"`
	FallbackDeniedReason string                     `json:"fallback_denied_reason,omitempty"`
	// ModelExecutionID is the stable isolated-worker identity. It keeps
	// concurrent extra-model receipts distinct even though they share a Todo.
	ModelExecutionID string               `json:"model_execution_id,omitempty"`
	StartedAt        time.Time            `json:"started_at"`
	FinishedAt       time.Time            `json:"finished_at,omitempty"`
	ExitCode         *int                 `json:"exit_code,omitempty"`
	ProducerID       string               `json:"producer_id,omitempty"`
	ArtifactScope    *ArtifactAccessScope `json:"artifact_scope,omitempty"`
	TranscriptRef    string               `json:"transcript_ref,omitempty"`
	// ProviderTranscriptRef is the opaque ID of the external provider's
	// bounded/redacted diagnostic artifact in Hufu's CAS. It is deliberately
	// separate from TranscriptRef, which is Hufu's task transcript used by
	// evidence manifests; it is never a filesystem path.
	ProviderTranscriptRef string `json:"provider_transcript_ref,omitempty"`
	// SubagentProvider/ProviderSessionID/ProviderTurnID/ExecutionWorldID/
	// WorkspaceBefore/WorkspaceAfter are Hufu-written provider provenance
	// (docs/architecture/execution-runtime.md). ProducerID may
	// continue to carry the isolated-worker identity, but these are the
	// dedicated provider/session fields — never overloaded onto ProducerID.
	// Reports/TUI/debug bundle (§37 PR-16) read these to show provider
	// identity without ever needing (or having access to) any provider
	// secret.
	SubagentProvider  string `json:"subagent_provider,omitempty"`
	ProviderSessionID string `json:"provider_session_id,omitempty"`
	ProviderTurnID    string `json:"provider_turn_id,omitempty"`
	ExecutionWorldID  string `json:"execution_world_id,omitempty"`
	WorkspaceBefore   string `json:"workspace_before,omitempty"`
	WorkspaceAfter    string `json:"workspace_after,omitempty"`
	// SubmittedResult retains a structurally valid but non-terminal worker
	// handoff for this exact attempt. It is evidence for a bounded replay and
	// must never satisfy the next attempt's requires-result contract.
	SubmittedResult *TaskResult `json:"submitted_result,omitempty"`
	// AcceptedResult preserves the complete terminal result of an isolated
	// fanout leaf after its verification and completion gates passed. It is
	// runtime-owned evidence, distinct from a non-terminal SubmittedResult.
	AcceptedResult   *TaskResult       `json:"accepted_result,omitempty"`
	RepairProvenance *RepairProvenance `json:"repair_provenance,omitempty"`
	// ResultCollection preserves work and collection progress independently of
	// terminal outcome. Its absence retains the historical tool protocol.
	ResultCollection *ResultCollectionCheckpoint `json:"result_collection,omitempty"`
	// VerifyResult holds the deliverable verification result for this attempt,
	// when one ran. Retained per-attempt so forensics can inspect the verify
	// command, exit code, stdout and stderr of each attempt even after the
	// todo-wide VerifyResult slot is cleared for the next retry (§5, §9).
	VerifyResult *VerificationResult `json:"verify_result,omitempty"`
	// StepBudget records this attempt's step consumption, so a truncated attempt
	// is distinguishable from one that chose to stop.
	StepBudget               *StepBudgetUsage           `json:"step_budget,omitempty"`
	ToolDispositions         []ToolExecutionDisposition `json:"tool_dispositions,omitempty"`
	ToolInvocations          []ToolInvocationReceipt    `json:"tool_invocations,omitempty"`
	ToolInvocationsTruncated int                        `json:"tool_invocations_truncated,omitempty"`
	// ToolSequence is the order of the tool calls this attempt executed, by
	// name only. Nil means hufu did not run the attempt's tools itself (an
	// external agent provider), so the sequence is unknown, not empty.
	ToolSequence           *ToolSequenceRecord `json:"tool_sequence,omitempty"`
	HandoffState           ResultHandoffState  `json:"handoff_state,omitempty"`
	WorkEmptyOutputLimit   bool                `json:"work_empty_output_limit,omitempty"`
	WorkReasoningOnlyLimit bool                `json:"work_reasoning_only_limit,omitempty"`
	// The sealed transcript holds the arguments. Keep their original receipt
	// and diagnostic separate from any subsequent correction history.
	WorkSubmissionRejection submissionRejectionEvidence `json:"work_submission_rejection,omitzero"`
	WorkSubmissionFailure   RepairFailureReason         `json:"work_submission_failure,omitempty"`
	Semantic                *SemanticRetrievalIdentity  `json:"semantic_retrieval,omitempty"`
	MemoryManifest          *MemoryInjectionManifest    `json:"memory_manifest,omitempty"`
	ContextManifest         *ContextInjectionManifest   `json:"context_manifest,omitempty"`
}

// Succeeded reports whether the runtime recorded an explicit successful
// terminal outcome for this execution attempt. A missing exit code is an
// incomplete/unknown receipt, never evidence of success. Keeping this rule on
// the canonical receipt type prevents audit, reports, and evidence selection
// from independently interpreting nil in incompatible ways.
func (receipt ExecutionReceipt) Succeeded() bool {
	return receipt.ExitCode != nil && *receipt.ExitCode == 0
}

// MarshalJSON keeps old receipts readable while preventing a newly written
// canonical receipt from dual-writing the retired SubagentProvider identity.
// Backend is populated from the Todo's admitted ExecutionTarget at the single
// receipt persistence boundary (TodoList.SetExecutionReceipt), rather than
// being inferred from mutable task-definition configuration.
// receiptExecutionTarget canonicalizes the target an attempt ran on for a
// receipt. A zero target (legacy or target-less attempts) stays zero so the
// receipt keeps deriving its backend from the Todo.
func receiptExecutionTarget(target execution.ExecutionTarget) execution.ExecutionTarget {
	if target.IsZero() {
		return execution.ExecutionTarget{}
	}
	target.Backend = execution.CanonicalTargetBackendName(target.Backend)
	return target
}

// receiptUsage returns nil for an attempt that reported no token usage, so
// consumers can tell "no usage recorded" from a real zero-token attempt.
func receiptUsage(usage ExecutionUsage) *ExecutionUsage {
	if usage == (ExecutionUsage{}) {
		return nil
	}
	return &usage
}

func (receipt ExecutionReceipt) MarshalJSON() ([]byte, error) {
	if err := normalizeExecutionReceiptSemantic(&receipt); err != nil {
		return nil, err
	}
	type executionReceiptWire ExecutionReceipt
	wire := executionReceiptWire(receipt)
	if wire.Backend != "" {
		wire.SubagentProvider = ""
	}
	return json.Marshal(wire)
}

// ArtifactExpectation describes an expected output artifact and its verification criteria.
type ArtifactExpectation struct {
	Name             string `json:"name" yaml:"name"`
	Locator          string `json:"locator" yaml:"locator"`
	MustBeFresh      bool   `json:"must_be_fresh,omitempty" yaml:"must-be-fresh,omitempty"`
	Required         bool   `json:"required,omitempty" yaml:"required,omitempty"`
	VerificationMode string `json:"verification_mode,omitempty" yaml:"verification-mode,omitempty"`
}

// UnmarshalJSON handles both snake_case and kebab-case keys.
func (a *ArtifactExpectation) UnmarshalJSON(data []byte) error {
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	a.Required = true // default to true if unspecified
	if v, ok := m["name"].(string); ok {
		a.Name = v
	}
	if v, ok := m["locator"].(string); ok {
		a.Locator = v
	}
	if v, ok := m["must_be_fresh"].(bool); ok {
		a.MustBeFresh = v
	}
	if v, ok := m["must-be-fresh"].(bool); ok {
		a.MustBeFresh = v
	}
	if v, ok := m["required"].(bool); ok {
		a.Required = v
	}
	if v, ok := m["verification_mode"].(string); ok {
		a.VerificationMode = v
	}
	if v, ok := m["verification-mode"].(string); ok {
		a.VerificationMode = v
	}
	return nil
}

// UnmarshalYAML handles both kebab-case and snake_case keys.
func (a *ArtifactExpectation) UnmarshalYAML(node *yaml.Node) error {
	var m map[string]interface{}
	if err := node.Decode(&m); err != nil {
		return err
	}
	a.Required = true // default to true if unspecified
	if v, ok := m["name"].(string); ok {
		a.Name = v
	}
	if v, ok := m["locator"].(string); ok {
		a.Locator = v
	}
	if v, ok := m["must_be_fresh"].(bool); ok {
		a.MustBeFresh = v
	}
	if v, ok := m["must-be-fresh"].(bool); ok {
		a.MustBeFresh = v
	}
	if v, ok := m["required"].(bool); ok {
		a.Required = v
	}
	if v, ok := m["verification_mode"].(string); ok {
		a.VerificationMode = v
	}
	if v, ok := m["verification-mode"].(string); ok {
		a.VerificationMode = v
	}
	return nil
}

// ArtifactVerifier is the core interface for objective artifact verification adapters.
// It MUST NOT invoke agents, LLMs, or open interactive terminal sessions.
type ArtifactVerifier interface {
	Verify(ctx context.Context, receipt ExecutionReceipt, expectation ArtifactExpectation) VerificationResult
}

// ArtifactProducerMeta represents optional companion metadata written alongside an artifact.
type ArtifactProducerMeta struct {
	RunID      string `json:"run_id,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	Attempt    *int   `json:"attempt,omitempty"`
	ProducerID string `json:"producer_id,omitempty"`
}

// ArtifactVerifierRegistry dispatches artifact verification based on VerificationMode or Locator.
type ArtifactVerifierRegistry struct {
	mu        sync.RWMutex
	verifiers map[string]ArtifactVerifier
	defaultV  ArtifactVerifier
}

// NewArtifactVerifierRegistry creates a registry initialized with the standard FileArtifactVerifier.
func NewArtifactVerifierRegistry(baseDir string) *ArtifactVerifierRegistry {
	r := &ArtifactVerifierRegistry{
		verifiers: make(map[string]ArtifactVerifier),
	}
	fileV := NewFileArtifactVerifier(baseDir)
	r.SetDefault(fileV)
	r.Register("file", fileV)
	r.Register("exists", fileV)
	return r
}

func (r *ArtifactVerifierRegistry) Register(mode string, v ArtifactVerifier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.verifiers[mode] = v
}

func (r *ArtifactVerifierRegistry) SetDefault(v ArtifactVerifier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defaultV = v
}

func (r *ArtifactVerifierRegistry) Get(mode string) (ArtifactVerifier, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.verifiers[mode]
	return v, ok
}

func (r *ArtifactVerifierRegistry) Verify(ctx context.Context, receipt ExecutionReceipt, expectation ArtifactExpectation) VerificationResult {
	mode := expectation.VerificationMode
	r.mu.RLock()
	v, ok := r.verifiers[mode]
	defV := r.defaultV
	r.mu.RUnlock()

	if !ok {
		if mode == "" || mode == "file" || mode == "exists" {
			if defV != nil {
				return defV.Verify(ctx, receipt, expectation)
			}
		}
		return VerificationResult{
			Command:  fmt.Sprintf("verifier:%s", mode),
			ExitCode: 1,
			Stderr:   fmt.Sprintf("unregistered verification mode %q for artifact %q", mode, expectation.Name),
		}
	}
	return v.Verify(ctx, receipt, expectation)
}

// FileArtifactVerifier is a file-system adapter for verifying file artifacts.
type FileArtifactVerifier struct {
	baseDir string
}

func NewFileArtifactVerifier(baseDir string) *FileArtifactVerifier {
	return &FileArtifactVerifier{baseDir: baseDir}
}

func (fv *FileArtifactVerifier) Verify(ctx context.Context, receipt ExecutionReceipt, expectation ArtifactExpectation) VerificationResult {
	start := time.Now()
	cmdStr := fmt.Sprintf("file_verifier:%s", expectation.Locator)

	path := expectation.Locator
	if !filepath.IsAbs(path) && fv.baseDir != "" {
		path = filepath.Join(fv.baseDir, path)
	}

	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			if !expectation.Required {
				return VerificationResult{
					Command:  cmdStr,
					ExitCode: 0,
					Stdout:   fmt.Sprintf("optional artifact file %q does not exist", expectation.Locator),
					Duration: time.Since(start),
				}
			}
			return VerificationResult{
				Command:  cmdStr,
				ExitCode: 1,
				Stderr:   fmt.Sprintf("artifact file %q does not exist", expectation.Locator),
				Duration: time.Since(start),
			}
		}
		return VerificationResult{
			Command:  cmdStr,
			ExitCode: 1,
			Stderr:   fmt.Sprintf("failed to stat artifact file %q: %v", expectation.Locator, err),
			Duration: time.Since(start),
		}
	}

	// Always validate companion producer metadata identity if companion metadata file exists,
	// independently of MustBeFresh.
	metaPath := path + ".json"
	if metaData, err := os.ReadFile(metaPath); err == nil {
		var meta ArtifactProducerMeta
		if jsonErr := json.Unmarshal(metaData, &meta); jsonErr == nil {
			if meta.Attempt != nil && *meta.Attempt != receipt.Attempt {
				return VerificationResult{
					Command:  cmdStr,
					ExitCode: 1,
					Stderr:   fmt.Sprintf("artifact producer attempt %d does not match receipt attempt %d", *meta.Attempt, receipt.Attempt),
					Duration: time.Since(start),
				}
			}
			if meta.RunID != "" && meta.RunID != receipt.RunID {
				return VerificationResult{
					Command:  cmdStr,
					ExitCode: 1,
					Stderr:   fmt.Sprintf("artifact producer run_id %q does not match receipt run_id %q", meta.RunID, receipt.RunID),
					Duration: time.Since(start),
				}
			}
			if meta.TaskID != "" && meta.TaskID != receipt.TaskID {
				return VerificationResult{
					Command:  cmdStr,
					ExitCode: 1,
					Stderr:   fmt.Sprintf("artifact producer task_id %q does not match receipt task_id %q", meta.TaskID, receipt.TaskID),
					Duration: time.Since(start),
				}
			}
			if meta.ProducerID != "" && receipt.ProducerID != "" && meta.ProducerID != receipt.ProducerID {
				return VerificationResult{
					Command:  cmdStr,
					ExitCode: 1,
					Stderr:   fmt.Sprintf("artifact producer_id %q does not match receipt producer_id %q", meta.ProducerID, receipt.ProducerID),
					Duration: time.Since(start),
				}
			}
		}
	}

	// Freshness timestamp verification
	if expectation.MustBeFresh {
		modTime := info.ModTime()
		if !receipt.StartedAt.IsZero() && !modTime.After(receipt.StartedAt) {
			return VerificationResult{
				Command:  cmdStr,
				ExitCode: 1,
				Stderr:   fmt.Sprintf("artifact file %q modtime (%s) is not after receipt start time (%s)", expectation.Locator, modTime.Format(time.RFC3339Nano), receipt.StartedAt.Format(time.RFC3339Nano)),
				Duration: time.Since(start),
			}
		}
	}

	return VerificationResult{
		Command:  cmdStr,
		ExitCode: 0,
		Stdout:   fmt.Sprintf("artifact %q verified successfully", expectation.Locator),
		Duration: time.Since(start),
	}
}
