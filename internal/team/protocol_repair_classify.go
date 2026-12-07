package team

import (
	"strings"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/utils"
)

// submitResultToolName is the name of the coordinator tool that workers call
// to submit a structured task result. Used as a constant so the repair
// failure classifier can identify submit_result calls in the repair turn's
// step history without hardcoding string literals at call sites.
const submitResultToolName = "submit_result"

// classifyRepairFailure determines the §7 sub-reason for a failed protocol
// repair attempt from the evidence produced by the repair turn.
//
// Inputs:
//   - steps: the StepResult slice returned by the repair agent run. When the
//     repair agent went through the real tool execution path, its steps
//     carry ToolCallContent and ToolResultContent parts that identify
//     whether submit_result was invoked and whether it returned an error.
//   - typedRes: the TaskResult stored via submit_result (nil when the tool was
//     never successfully invoked, e.g. invalid JSON, missing summary, or the
//     tool was not called at all).
//
// Returns:
//   - reason: one of RepairFailureNoToolCall, RepairFailureInvalidSchema, or
//     RepairFailureProgressNotFinal. Empty when the repair succeeded (no
//     failure to classify).
//   - reclassifyExecution: true when reason == RepairFailureProgressNotFinal,
//     signalling the caller must treat the task as an execution failure
//     (FailureExecution) rather than a protocol failure and must NOT count
//     it toward protocol repair statistics (§7).
//
// The function is a pure, side-effect-free classification of evidence; it
// does not inspect business semantics, only structural signals:
//  1. Was submit_result called at all? (steps or isLocalSubmittedResultSource(typedRes.Source))
//  2. If called, did it return an error? (tool result is_error, or no stored result)
//  3. If it stored a result, is the status completion-capable ("success" or
//     "completed_with_gaps") or a
//     progress update (partial/failed/blocked)?
//
// Refs: docs/archive/implementation-plans/generic-task-reliability.md §7
func classifyRepairFailure(steps []fantasy.StepResult, typedRes *TaskResult) (reason RepairFailureReason, reclassifyExecution bool) {
	// A successful repair produces a valid submitted result; nothing to classify.
	if typedRes != nil && isLocalSubmittedResultSource(typedRes.Source) && validateCompletedTaskResult(typedRes) == nil {
		return "", false
	}

	calledSubmitResult, toolReturnedError := scanRepairStepsForSubmitResult(steps)

	// Determine whether submit_result was invoked, combining the step scan
	// (authoritative in the production path) with the stored-result signal
	// (fallback for test seams that bypass tool execution).
	submitCalled := calledSubmitResult || (typedRes != nil && isLocalSubmittedResultSource(typedRes.Source))

	if !submitCalled {
		// The repair turn did not invoke submit_result at all.
		return RepairFailureNoToolCall, false
	}

	// submit_result was invoked but did not yield a valid stored result.
	if typedRes == nil || !isLocalSubmittedResultSource(typedRes.Source) {
		// The tool ran but returned an error (invalid JSON, missing summary,
		// invalid status) so storeSubmittedTaskResult was never called.
		// When we have no step evidence of an error either, fall back to
		// invalid_schema as the safer classification (the tool was called but
		// did not produce an acceptable schema).
		_ = toolReturnedError // Legacy responses have no structured classification.
		if reason := submissionFailureFromSteps(steps); reason != "" {
			return reason, false
		}
		return RepairFailureInvalidSchema, false
	}

	// A result was stored. A non-completion status means the worker reported a
	// progress update (partial/failed/blocked) rather than a final outcome.
	// Per §7 this is reclassified as an execution failure, not a protocol
	// failure, and must not count toward protocol repair statistics.
	switch typedRes.Status {
	case "partial", "failed", "blocked":
		return RepairFailureProgressNotFinal, true
	default:
		// Submitted with an unrecognised status — treat as a schema problem.
		return RepairFailureInvalidSchema, false
	}
}

// scanRepairStepsForSubmitResult walks the repair turn's step history looking
// for submit_result tool calls and their results.
//
// Returns:
//   - called: true if at least one ToolCallContent with ToolName ==
//     submitResultToolName was found.
//   - resultError: true if the corresponding ToolResultContent is an error
//     response (fantasy.ToolResultOutputContentError), indicating the tool
//     rejected the submitted arguments (invalid schema).
//
// When the repair agent is a test seam that returns empty steps, both return
// values are false and the caller falls back to the typedRes signal.
func scanRepairStepsForSubmitResult(steps []fantasy.StepResult) (called, resultError bool) {
	for _, step := range steps {
		for _, tc := range step.Content.ToolCalls() {
			if tc.ToolName == submitResultToolName {
				called = true
			}
		}
		for _, tr := range step.Content.ToolResults() {
			if tr.ToolName != submitResultToolName {
				continue
			}
			called = true
			if _, isErr := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](tr.Result); isErr {
				resultError = true
			}
		}
	}
	return called, resultError
}

// repairValidationError returns the latest bounded submit_result rejection
// from a repair turn. Tool output is runtime-owned evidence; passing it into a
// schema-only retry keeps the repair coupled to the active generated schema
// without duplicating field limits in prompts or agent definitions.
func repairValidationError(steps []fantasy.StepResult) string {
	if failure := submissionFailureDetails(steps); failure.Reason != "" {
		return schemaRepairDiagnostic(failure.diagnostic)
	}
	// Older responses did not carry a typed submission failure.
	var latest string
	for _, step := range steps {
		for _, result := range step.Content.ToolResults() {
			if result.ToolName != submitResultToolName || submissionFailureMetadata(result.ClientMetadata) == ignoredSiblingSubmission {
				continue
			}
			message, isError := toolResultOutputText(result.Result)
			if isError && strings.TrimSpace(message) != "" {
				latest = message
			}
		}
	}
	return utils.TruncateRunes(strings.TrimSpace(latest), 2000)
}

// stoppingSubmissionEvidence identifies the tool rejection that ended the
// work stream or the final result-only repair.
func stoppingSubmissionEvidence(receipt *ExecutionReceipt) (receiptID, diagnostic string) {
	if receipt == nil || receipt.RepairProvenance == nil {
		return "", ""
	}
	proof := receipt.RepairProvenance
	exhaustedSchemaRepair := proof.Attempted && proof.FailureReason == RepairFailureInvalidSchema
	if proof.Success || !isTerminalResultSubmissionFailure(proof.FailureReason) && !exhaustedSchemaRepair {
		return "", ""
	}
	if !proof.Attempted {
		return proof.SubmissionReceiptID, proof.Error
	}
	if len(proof.History) > 0 {
		last := proof.History[len(proof.History)-1]
		if !last.Success && last.FailureReason == proof.FailureReason {
			return last.SubmissionReceiptID, last.Error
		}
	}
	return "", ""
}

func latestRepairAttemptError(history []RepairAttemptProvenance) string {
	for index := len(history) - 1; index >= 0; index-- {
		if message := strings.TrimSpace(history[index].Error); message != "" {
			return message
		}
	}
	return "runtime did not preserve a field-specific validation message"
}

func schemaRepairDiagnostic(message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return "runtime did not preserve a field-specific validation message"
	}
	return utils.TruncateRunes(utils.RedactSecrets(message), 2000)
}

// protocolRepairValidationDiagnostic identifies a terminal schema rejection
// from the current receipt, rather than an earlier failed observation. Keep
// field-specific diagnostics separate from the stable failure fingerprint.
func protocolRepairValidationDiagnostic(receipt *ExecutionReceipt) (string, bool) {
	if receipt == nil || receipt.RepairProvenance == nil {
		return "", false
	}
	provenance := receipt.RepairProvenance
	if !provenance.Attempted || provenance.Success || provenance.FailureReason != RepairFailureInvalidSchema {
		return "", false
	}
	if len(provenance.History) == 0 {
		return schemaRepairDiagnostic(""), true
	}
	last := provenance.History[len(provenance.History)-1]
	if last.Success || last.FailureReason != RepairFailureInvalidSchema {
		return "", false
	}
	return schemaRepairDiagnostic(last.Error), true
}
