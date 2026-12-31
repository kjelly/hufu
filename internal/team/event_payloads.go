package team

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/executioncompat"
)

// Event payloads intentionally contain references and redacted summaries,
// never raw transcripts or canonical context content. The structs only model
// fields required to validate terminal/reducer-consumed records; legacy v1
// records continue through the compatibility path below.
type SessionMessageEventPayload struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type TaskTransitionEventPayload struct {
	ID                      string             `json:"id"`
	Status                  string             `json:"status"`
	ResultRepairGrant       *ResultRepairGrant `json:"result_repair_grant,omitempty"`
	ExecutionReceipt        *ExecutionReceipt  `json:"execution_receipt,omitempty"`
	WorksetBinding          *WorksetBinding    `json:"workset_binding,omitempty"`
	ReleaseDeferredDispatch bool               `json:"release_deferred_dispatch,omitempty"`
}

type RunFinishedEventPayload struct {
	Outcome              RunOutcome                   `json:"outcome"`
	GoalSatisfied        bool                         `json:"goal_satisfied,omitempty"`
	GoalMode             GoalMode                     `json:"goal_mode,omitempty"`
	Response             string                       `json:"response,omitempty"`
	Reason               string                       `json:"reason,omitempty"`
	Warnings             []string                     `json:"warnings,omitempty"`
	StopReason           StopReason                   `json:"stop_reason,omitempty"`
	ExitCode             int                          `json:"exit_code,omitempty"`
	UnresolvedTasks      []TaskReference              `json:"unresolved_tasks,omitempty"`
	Acceptance           *AcceptanceResult            `json:"acceptance,omitempty"`
	Stats                *RunStats                    `json:"stats,omitempty"`
	Metrics              *RunMetrics                  `json:"metrics,omitempty"`
	RunInputs            *RunInputSnapshot            `json:"run_inputs,omitempty"`
	RunInputOriginRunID  string                       `json:"run_input_origin_run_id,omitempty"`
	EvidenceManifest     *EvidenceManifest            `json:"evidence_manifest,omitempty"`
	InputBoundAssertions []InputBoundAssertionSummary `json:"input_bound_assertions,omitempty"`
}

// RunCancellationRequestedPayload records the exact runtime boundary that
// changed a graceful wrap-up into context cancellation. It intentionally
// contains no task or model output.
type RunCancellationRequestedPayload struct {
	RunID                 string `json:"run_id"`
	BranchID              string `json:"branch_id"`
	RequestedAt           string `json:"requested_at"`
	Status                string `json:"status"`
	ReasonCode            string `json:"reason_code"`
	Source                string `json:"source"`
	GracefulTimeoutMillis int64  `json:"graceful_timeout_millis,omitzero"`
}

// ValidateEventPayload validates an event after EventStore has filled its
// identity and redacted its payload, but before it becomes durable. Schema v1
// is deliberately accepted as a read/replay compatibility format. Unknown
// event types are accepted so a newer writer cannot make an older reader lose
// an otherwise valid hash chain.
func ValidateEventPayload(event RunEvent) error {
	if event.SchemaVersion <= 0 {
		return fmt.Errorf("event schema version must be positive")
	}
	if strings.TrimSpace(event.Type) == "" {
		return fmt.Errorf("event type is empty")
	}
	// Schema v1 intentionally allowed sparse events. Preserve those old
	// workspaces (and their hash chains); v2 introduced the event-first
	// contract, which requires complete durable identity.
	missingRun := strings.TrimSpace(event.RunID) == "" && event.Type != string(EventDerivedForkCreated)
	if event.SchemaVersion >= eventStoreStrictSchemaVersion && (strings.TrimSpace(event.ID) == "" || missingRun || strings.TrimSpace(event.SessionID) == "" || strings.TrimSpace(event.Actor) == "" || strings.TrimSpace(event.Timestamp) == "") {
		return fmt.Errorf("event identity is incomplete")
	}
	if len(event.Payload) > 0 && !json.Valid(event.Payload) {
		return fmt.Errorf("event %q payload is not valid JSON", event.Type)
	}
	if IsTerminalEvent(event.Type) && IsEmptyPayload(event.Payload) {
		return fmt.Errorf("terminal event %q has empty payload", event.Type)
	}
	if event.Type == string(EventContractRecovery) {
		_, err := decodeContractRecovery(event)
		return err
	}
	if event.Type == string(EventTaskAuthorization) {
		_, err := decodeTaskAuthorization(event)
		return err
	}
	if event.Type == string(EventHistoricalResultsGranted) {
		_, err := decodeHistoricalResultGrants(event)
		return err
	}
	if event.Type == string(EventDerivedForkCreated) {
		_, err := decodeDerivedForkCreated(event)
		return err
	}
	if event.SchemaVersion == eventStoreLegacySchemaVersion {
		return nil
	}
	return validateCurrentEventPayload(event)
}

func validateCurrentEventPayload(event RunEvent) error {
	if err := validateTaskMediaEventFields(event); err != nil {
		return err
	}
	switch EventType(event.Type) {
	case EventStructuredStepReceiptRecorded:
		_, err := decodeStructuredStepReceiptEvent(event)
		return err
	case EventStructuredStepInvocationObserved:
		_, err := decodeStructuredStepInvocation(event)
		return err

	case EventArtifactReadCoverageObserved:
		return validateArtifactReadObservationEvent(event)
	case EventMediaInputAdmitted:
		_, err := decodeMediaInputEvent(event)
		return err
	case EventTaskMediaBound:
		_, err := decodeTaskMediaEvent(event)
		return err
	case EventMediaProviderAdmitted:
		_, err := decodeMediaProviderEvent(event)
		return err
	case EventToolMediaPublished:
		_, err := decodeToolMediaPublication(event)
		return err
	case EventMediaConsumerBound:
		_, err := decodeMediaConsumerEvent(event)
		return err
	default:
		return validateNonMediaEventPayload(event)
	}
}

func validateNonMediaEventPayload(event RunEvent) error {
	switch EventType(event.Type) {
	case EventPhasePublishIntent, EventPhasePathStarted, EventPhasePublished:
		_, err := decodePhasePublish(event)
		return err
	case EventContributionStaged:
		return validateContributionEvent(event)
	case EventDecisionArtifactObserved, EventArtifactEvidenceObserved:
		return validateDecisionObservationEvent(event)
	case EventToolObservationRecorded, EventToolObservationRead:
		return validateToolObservationEvent(event)
	case EventDecisionPrimitiveStarted, EventDecisionPrimitiveSettled, EventDecisionPrimitiveReused:
		return validateDecisionPrimitiveEvent(event)
	case EventControlDecisionObserved:
		return validateControlDecisionEvent(event)
	case EventRecoveryChangeObserved:
		return validateRecoveryChangeEvent(event)
	case EventStrategyChangeEvaluated, EventStrategyChangeRejected:
		return validateStrategyChangeEvent(event)
	case EventWrapUpPhase, EventRunCancellationRequested:
		return validateRunLifecycleControlPayload(event)
	case EventWorkflowStateChanged:
		return validateWorkflowStateChangedPayload(event)
	case EventWorkflowCycleStarted:
		_, err := decodeWorkflowCycleStarted(event)
		return err
	case EventUserMessageAdded, EventAssistantMessageAdded:
		var payload SessionMessageEventPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return fmt.Errorf("decode %s payload: %w", event.Type, err)
		}
		if strings.TrimSpace(payload.Content) == "" {
			return fmt.Errorf("%s payload has empty content", event.Type)
		}
	case EventTaskResultCandidate:
		return validateResultCandidateEvent(event)
	case EventTaskResultCollectionCheckpointed:
		return validateResultCollectionEvent(event)
	case EventTaskResultPayloadReconciled:
		_, err := decodeResultPayloadReconciliation(event)
		return err
	case EventTaskCreated, EventTaskPlanned, EventTaskStarted, EventTaskVerifying, EventTaskPaused, EventTaskCompleted, EventTaskFailed, EventTaskBlocked, EventTaskSkipped, EventTaskProtocolIncomplete, EventTaskCancelled, EventTaskRemoved, EventTaskResolution:
		return validateTaskTransitionEventPayload(event)
	case EventRunFinished:
		return validateRunFinishedEventPayload(event)
	case EventTeamActionProposed:
		return validateTeamActionProposedPayload(event)
	case EventProviderTokenReserved:
		_, err := decodeProviderTokenReservation(event)
		return err
	case EventProviderInvocationSettled:
		_, err := decodeProviderInvocationSettlement(event)
		return err
	case EventCostPriceSnapshotResolved, EventCostReservationCommitted, EventCostSettled, EventCostBudgetWarning, EventCostBudgetDenied:
		costEvent, err := cost.DecodeEvent(event.Type, event.Payload)
		if err != nil {
			return err
		}
		if costEventRunID(costEvent) != event.RunID {
			return fmt.Errorf("%s payload run_id does not match event envelope", event.Type)
		}
		if costEventTaskID(costEvent) != event.TaskID || costEventAttempt(costEvent) != event.Attempt {
			return fmt.Errorf("%s payload task occurrence does not match event envelope", event.Type)
		}
	case EventRunInputsResolved:
		var snapshot RunInputSnapshot
		decoder := json.NewDecoder(bytes.NewReader(event.Payload))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&snapshot); err != nil {
			return fmt.Errorf("decode run_inputs_resolved payload: %w", err)
		}
		var trailing any
		if err := decoder.Decode(&trailing); err == nil {
			return fmt.Errorf("decode run_inputs_resolved payload: trailing JSON value")
		} else if err != io.EOF {
			return fmt.Errorf("decode run_inputs_resolved trailing JSON: %w", err)
		}
		if err := ValidateRunInputSnapshot(&snapshot); err != nil {
			return fmt.Errorf("invalid run_inputs_resolved payload: %w", err)
		}
		if snapshot.RunID != event.RunID {
			return fmt.Errorf("run_inputs_resolved payload run_id does not match event envelope")
		}
	case EventRuleRevisionSnapshotBound, EventRuleRevisionNotified, EventRuleRevisionDecision, EventRuleRevisionRecompiled:
		return validateRuleRevisionEventPayload(event)
	case EventExecutionCompatibilityObserved:
		var payload ExecutionCompatibilityObservedPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return fmt.Errorf("decode execution compatibility observation payload: %w", err)
		}
		if err := validateExecutionCompatibilityObservedPayload(payload); err != nil {
			return err
		}
	case EventDecisionRunOpened, EventDecisionRunAttached,
		EventPrimaryDecisionPrepared, EventPrimaryDecisionAdmitted,
		EventDecisionRoleCallStarted, EventDecisionRoleCallUnconfirmed,
		EventDecisionRoleCallSettled, EventPrimaryDecisionBlocked,
		EventPrimaryDecisionBound, EventPrimaryDecisionInvalidated:
		return validateDecisionCorrectnessEvent(event)
	}
	return nil
}

func validateTaskTransitionEventPayload(event RunEvent) error {
	if strings.TrimSpace(event.TaskID) == "" {
		return fmt.Errorf("%s event has empty task id", event.Type)
	}
	var payload TaskTransitionEventPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return fmt.Errorf("decode %s payload: %w", event.Type, err)
	}
	if grant := payload.ResultRepairGrant; grant != nil && grant.Recovery != nil {
		if err := validateCollectionRecoveryGrantEvent(event, grant, payload.ExecutionReceipt, payload.WorksetBinding); err != nil {
			return err
		}
	}
	if payload.ReleaseDeferredDispatch && (event.Type != string(EventTaskCreated) || payload.Status != string(TaskPending) || payload.ExecutionReceipt != nil) {
		return fmt.Errorf("invalid deferred dispatch release event")
	}
	// Old task_started records did not always carry id/status. Keep schema
	// v1 replayable while enforcing the complete v2 transition contract.
	if strings.TrimSpace(payload.ID) == "" || strings.TrimSpace(payload.Status) == "" {
		return fmt.Errorf("%s payload lacks task transition identity", event.Type)
	}
	return nil
}

func validateRunLifecycleControlPayload(event RunEvent) error {
	switch EventType(event.Type) {
	case EventWrapUpPhase:
		var payload PendingWrapUp
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return fmt.Errorf("decode wrap_up_phase payload: %w", err)
		}
		if strings.TrimSpace(payload.RunID) == "" || payload.RunID != event.RunID || strings.TrimSpace(payload.BranchID) == "" || strings.TrimSpace(payload.RequestedAt) == "" {
			return fmt.Errorf("wrap_up_phase payload has invalid run binding")
		}
	case EventRunCancellationRequested:
		var payload RunCancellationRequestedPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return fmt.Errorf("decode run_cancellation_requested payload: %w", err)
		}
		if strings.TrimSpace(payload.RunID) == "" || payload.RunID != event.RunID ||
			strings.TrimSpace(payload.BranchID) == "" || strings.TrimSpace(payload.RequestedAt) == "" ||
			payload.Status != "cancellation_requested" || strings.TrimSpace(payload.ReasonCode) == "" ||
			strings.TrimSpace(payload.Source) == "" || payload.GracefulTimeoutMillis < 0 {
			return fmt.Errorf("run_cancellation_requested payload is invalid")
		}
	}
	return nil
}

func validateRunFinishedEventPayload(event RunEvent) error {
	var payload RunFinishedEventPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return fmt.Errorf("decode run_finished payload: %w", err)
	}
	if payload.Outcome == "" {
		return fmt.Errorf("run_finished payload lacks outcome")
	}
	if len(payload.Warnings) > maxRunWarnings {
		return fmt.Errorf("run_finished payload has too many warnings")
	}
	for index, warning := range payload.Warnings {
		if strings.TrimSpace(warning) == "" || len([]rune(warning)) > maxRunWarningRunes {
			return fmt.Errorf("run_finished warning %d is invalid", index)
		}
	}
	if payload.RunInputs != nil {
		if err := ValidateRunInputSnapshot(payload.RunInputs); err != nil {
			return fmt.Errorf("run_finished payload has invalid run inputs: %w", err)
		}
		if payload.RunInputs.RunID != event.RunID && payload.RunInputOriginRunID != payload.RunInputs.RunID {
			return fmt.Errorf("run_finished run input snapshot does not match event run or declared recovery origin")
		}
	}
	if payload.RunInputOriginRunID != "" && (payload.RunInputs == nil || payload.RunInputOriginRunID != payload.RunInputs.RunID || payload.RunInputOriginRunID == event.RunID) {
		return fmt.Errorf("run_finished recovery input origin is invalid")
	}
	if err := ValidateEvidenceRecoveryInputs(payload.EvidenceManifest, payload.RunInputs); err != nil {
		return err
	}
	if len(payload.InputBoundAssertions) > maxRunInputEvidenceItems {
		return fmt.Errorf("run_finished payload has too many input-bound assertions")
	}
	if len(payload.InputBoundAssertions) > 0 && payload.RunInputs == nil {
		return fmt.Errorf("run_finished payload has input-bound assertions without run inputs")
	}
	for index, assertion := range payload.InputBoundAssertions {
		if strings.TrimSpace(assertion.Criterion) == "" || strings.TrimSpace(assertion.SourceTask) == "" || strings.TrimSpace(assertion.Output) == "" || len(assertion.Assertion) > maxRunInputResolverDiagnosticBytes {
			return fmt.Errorf("run_finished input-bound assertion %d is invalid", index)
		}
		if assertion.State != "passed" && assertion.State != "failed" {
			return fmt.Errorf("run_finished input-bound assertion %d has invalid state %q", index, assertion.State)
		}
		if len(assertion.Evidence) > maxRunInputEvidenceItems {
			return fmt.Errorf("run_finished input-bound assertion %d has too much evidence", index)
		}
	}
	return nil
}

func validateExecutionCompatibilityObservedPayload(payload ExecutionCompatibilityObservedPayload) error {
	if payload.SchemaVersion != executionCompatibilityObservationSchemaVersion {
		return fmt.Errorf("execution compatibility observation has unsupported schema version %d", payload.SchemaVersion)
	}
	if len(payload.Counts) == 0 {
		return fmt.Errorf("execution compatibility observation has no feature counts")
	}
	for feature, count := range payload.Counts {
		if !isExecutionCompatibilityFeature(feature) {
			return fmt.Errorf("execution compatibility observation has unknown feature %q", feature)
		}
		if count <= 0 {
			return fmt.Errorf("execution compatibility observation feature %q has non-positive count", feature)
		}
	}
	return nil
}

func isExecutionCompatibilityFeature(feature executioncompat.Feature) bool {
	switch feature {
	case executioncompat.FeatureLocalAlias,
		executioncompat.FeatureProviderShadowFields,
		executioncompat.FeatureLegacyProviderBinding,
		executioncompat.FeatureProviderSessionEvent,
		executioncompat.FeatureLegacyReceiptProvider,
		executioncompat.FeatureLegacyPolicyRoute,
		executioncompat.FeatureLegacyResumeMigration:
		return true
	default:
		return false
	}
}
