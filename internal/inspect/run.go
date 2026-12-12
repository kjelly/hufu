package inspect

import (
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/auditverify"
	"github.com/kjelly/hufu/internal/buildinfo"
	"github.com/kjelly/hufu/internal/team"
)

type TaskSummary struct {
	Total      int `json:"total"`
	Done       int `json:"done"`
	Unresolved int `json:"unresolved"`
}

// AttemptSummary counts the run's execution receipts in Total and Failed.
// Lifecycle counts its dispatches as the worker hub projects them from
// lifecycle events, so a dispatch that ended without a receipt still shows.
type AttemptSummary struct {
	Total     int                     `json:"total"`
	Failed    int                     `json:"failed"`
	Lifecycle LifecycleAttemptSummary `json:"lifecycle"`
}

type RunData struct {
	AcceptanceRetry   *team.FinalAcceptanceRetryAssessment `json:"acceptance_retry,omitempty"`
	HufuBuild         *buildinfo.Info                      `json:"hufu_build,omitempty"`
	RequestAcceptance *RequestAcceptanceSummary            `json:"request_acceptance,omitempty"`
	RunID             string                               `json:"run_id"`
	TerminalEventID   string                               `json:"terminal_event_id,omitempty"`
	Outcome           string                               `json:"outcome,omitempty"`
	GoalSatisfied     bool                                 `json:"goal_satisfied,omitzero"`
	StopReason        string                               `json:"stop_reason,omitempty"`
	Acceptance        string                               `json:"acceptance"`
	Completion        string                               `json:"completion"`
	TaskSummary       TaskSummary                          `json:"task_summary"`
	AttemptSummary    AttemptSummary                       `json:"attempt_summary"`
	EvidenceRefs      []string                             `json:"evidence_refs"`
}

// Inspect projections expose statuses and opaque refs. Request text and quoted
// tool output remain in the explicitly requested result/evidence views.
type RequestAcceptanceSummary struct {
	Error          string                          `json:"error,omitempty"`
	SnapshotID     string                          `json:"snapshot_id"`
	SnapshotHash   string                          `json:"snapshot_hash"`
	RequestCovered bool                            `json:"request_covered"`
	Passed         bool                            `json:"passed"`
	Checks         []RequestAcceptanceCheckSummary `json:"checks"`
}

type RequestAcceptanceCheckSummary struct {
	ID                      string   `json:"id"`
	Required                bool     `json:"required"`
	Verification            string   `json:"verification"`
	Status                  string   `json:"status"`
	EvidenceRefs            []string `json:"evidence_refs"`
	DeliveryMatch           string   `json:"delivery_match,omitempty"`
	DeliveryExtent          string   `json:"delivery_extent,omitempty"`
	DeliverySource          string   `json:"delivery_source,omitempty"`
	DeliveryGapCount        int      `json:"delivery_gap_count,omitzero"`
	DeliveryLimitationCount int      `json:"delivery_limitation_count,omitzero"`
	MaterialForm            string   `json:"material_form,omitempty"`
	MaterialAdequate        *bool    `json:"material_adequate,omitempty"`
}

func summarizeRequestAcceptance(review *team.RequestAcceptanceResult) *RequestAcceptanceSummary {
	if review == nil {
		return nil
	}
	result := &RequestAcceptanceSummary{SnapshotID: review.SnapshotID, SnapshotHash: review.SnapshotHash,
		RequestCovered: review.RequestCovered, Passed: review.Validate() == nil, Error: review.Error}
	for _, requirement := range review.Contract.Requirements {
		check := RequestAcceptanceCheckSummary{ID: requirement.ID, Required: requirement.Required,
			Verification: requirement.Verification, Status: "missing", EvidenceRefs: []string{}}
		if review.Error != "" {
			check.Status = "unavailable"
		}
		for _, reviewed := range review.Checks {
			if reviewed.ID == requirement.ID {
				check.Status = reviewed.Status
				if delivery := reviewed.Delivery; delivery != nil {
					check.DeliveryMatch = requestDeliveryDimension(delivery.Match, "requested", "allowed_substitute", "none", "unknown")
					check.DeliveryExtent = requestDeliveryDimension(delivery.Extent, "full", "relevant_parts", "partial", "unknown", "not_applicable")
					check.DeliverySource = requestDeliveryDimension(delivery.Source, "primary", "secondary", "unknown", "not_applicable")
					check.DeliveryGapCount = len(delivery.Gaps)
					check.DeliveryLimitationCount = len(delivery.Limitations)
				}
				for _, proof := range reviewed.Evidence {
					reference := proof.ArtifactID
					if reference == "" {
						reference = proof.ArtifactHash
					}
					if reference != "" && !slices.Contains(check.EvidenceRefs, reference) {
						check.EvidenceRefs = append(check.EvidenceRefs, reference)
					}
				}
				break
			}
		}
		if review.MaterialReview != nil {
			for _, material := range review.MaterialReview.Checks {
				if material.ID == requirement.ID {
					check.MaterialForm = requestDeliveryDimension(material.Form, "direct", "faithful_copy", "authorized_substitute", "indirect", "unknown")
					check.MaterialAdequate = new(material.Adequate)
				}
			}
		}
		result.Checks = append(result.Checks, check)
	}
	return result
}

func requestDeliveryDimension(value string, allowed ...string) string {
	if slices.Contains(allowed, value) {
		return value
	}
	return "unknown"
}

type AttemptData struct {
	WorkStopReason     string `json:"work_stop_reason,omitempty"`
	Attempt            int    `json:"attempt"`
	ModelExecutionID   string `json:"model_execution_id,omitempty"`
	ProducerID         string `json:"producer_id,omitempty"`
	Backend            string `json:"backend,omitempty"`
	ExecutionTarget    string `json:"execution_target,omitempty"`
	ExitCode           *int   `json:"exit_code,omitempty"`
	VerificationStatus string `json:"verification_status"`
	VerificationRef    string `json:"verification_ref,omitempty"`
	Winning            bool   `json:"winning,omitzero"`

	ToolLoop *team.ToolLoopEvidence `json:"tool_loop,omitempty"`
	// Recovery compares the attempt with the previous attempt of the same
	// task occurrence; it is nil when no observation was recorded.
	Recovery *AttemptRecoveryData `json:"recovery,omitempty"`
}

// AttemptRecoveryData is the content-free recovery_change_observed summary
// for one attempt.
type AttemptRecoveryData struct {
	Comparison        string   `json:"comparison"`
	Reason            string   `json:"reason,omitempty"`
	PreviousAttempt   int      `json:"previous_attempt,omitempty"`
	ChangedDimensions []string `json:"changed_dimensions,omitempty"`
	UnknownDimensions []string `json:"unknown_dimensions,omitempty"`
	NotTracked        []string `json:"not_tracked,omitempty"`
}

// ReplanData is one strategy_change_evaluated comparison of a task that
// was dispatched in place of a replan_required failure with that failure.
type ReplanData struct {
	PreviousTaskID      string   `json:"previous_task_id"`
	Link                string   `json:"link"`
	Mode                string   `json:"mode"`
	Phase               string   `json:"phase"`
	Attempt             int      `json:"attempt,omitempty"`
	MateriallyDifferent bool     `json:"materially_different"`
	ChangedDimensions   []string `json:"changed_dimensions,omitempty"`
	UnknownDimensions   []string `json:"unknown_dimensions,omitempty"`
}

type TaskData struct {
	StructuredSteps   []team.StructuredStepMetadata `json:"structured_steps"`
	HufuBuild         *buildinfo.Info               `json:"hufu_build,omitempty"`
	ResultCandidate   *ResultCandidateData          `json:"result_candidate,omitempty"`
	RunID             string                        `json:"run_id"`
	TaskID            string                        `json:"task_id"`
	Status            string                        `json:"status"`
	Phase             string                        `json:"phase,omitempty"`
	AgentID           string                        `json:"agent_id,omitempty"`
	ExecutionTarget   string                        `json:"execution_target,omitempty"`
	ExecutionTopology []string                      `json:"execution_topology"`
	Attempts          []AttemptData                 `json:"attempts"`
	Dispatches        []DispatchData                `json:"dispatches,omitempty"`
	RetryDisposition  string                        `json:"retry_disposition,omitempty"`
	FailureClass      string                        `json:"failure_class,omitempty"`
	ReasonCode        string                        `json:"reason_code,omitempty"`
	RecoveryState     string                        `json:"recovery_state,omitempty"`
	Reconciliation    *ReconciliationData           `json:"reconciliation,omitempty"`
	Failure           *team.FailureEventPayload     `json:"failure,omitempty"`
	ArtifactRefs      []string                      `json:"artifact_refs"`
	ContextRefs       []string                      `json:"context_refs"`
	MemoryRefs        []string                      `json:"memory_refs"`
	KnowledgeCoverage *KnowledgeCoverageData        `json:"knowledge_coverage,omitempty"`
	SideEffect        string                        `json:"side_effect,omitempty"`
	CatalogAction     *CatalogActionData            `json:"catalog_action,omitempty"`
	Replans           []ReplanData                  `json:"replans,omitempty"`
}

// ReconciliationData is bounded evidence for the selected task attempt.
// Historical decisions without a source are explicitly unknown.
type ReconciliationData struct {
	Attempt  int    `json:"attempt"`
	Source   string `json:"source"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

// CatalogActionData identifies the catalog action a task ran. Arguments are
// shown only by hash; their values need a debug bundle.
type CatalogActionData struct {
	ActionID      string   `json:"action_id"`
	EntryHash     string   `json:"entry_hash"`
	ArgumentsHash string   `json:"arguments_hash"`
	InvocationID  string   `json:"invocation_id"`
	ProposalIDs   []string `json:"proposal_ids,omitempty"`
}

type selectedRun struct {
	raw           []team.RunEvent
	runEvents     []team.RunEvent
	taskEvents    []team.RunEvent
	terminal      *team.RunEvent
	terminalIndex int
}

func InspectRun(ctx context.Context, query InspectQuery) (*Envelope, error) {
	if err := query.Validate(KindRun); err != nil {
		return nil, err
	}
	lineage, err := LoadLineage(ctx, query)
	if err != nil {
		return nil, err
	}
	data, _, _, err := projectRunData(ctx, query, lineage)
	if err != nil {
		return nil, err
	}
	return envelope(KindRun, query, lineage.BranchID, data), nil
}

func projectRunData(ctx context.Context, query InspectQuery, lineage Lineage) (RunData, selectedRun, []*team.TodoItem, error) {
	selected, err := selectRun(lineage, query)
	if err != nil {
		return RunData{}, selectedRun{}, nil, err
	}
	tasks, err := team.ReplayTodoList(selected.taskEvents)
	if err != nil {
		return RunData{}, selectedRun{}, nil, fmt.Errorf("%w: replay tasks for run %q: %v", ErrIntegrity, query.RunID, err)
	}
	explanation, err := auditverify.ExplainLineageRun(ctx, query.Workspace, query.RunID, selected.raw)
	if err != nil {
		return RunData{}, selectedRun{}, nil, classifyProjectionError(query.RunID, err)
	}

	dispatches, err := runDispatches(ctx, tasks, lineage, query)
	if err != nil {
		return RunData{}, selectedRun{}, nil, err
	}
	attemptSummary := summarizeAttempts(tasks, query.RunID)
	attemptSummary.Lifecycle = summarizeDispatches(dispatches)

	data := RunData{
		HufuBuild:      runBuild(selected.raw, query.RunID),
		RunID:          query.RunID,
		Acceptance:     "unavailable",
		Completion:     "unavailable",
		TaskSummary:    summarizeTasks(tasks),
		AttemptSummary: attemptSummary,
		EvidenceRefs:   []string{},
	}
	if selected.terminal != nil {
		data.TerminalEventID = selected.terminal.ID
		projected := team.ReduceToSessionData(selected.raw[:selected.terminalIndex+1])
		if projected == nil || projected.RunResult == nil || projected.RunResult.RunID != query.RunID {
			return RunData{}, selectedRun{}, nil, fmt.Errorf("%w: terminal event %q did not reduce to run %q", ErrIntegrity, selected.terminal.ID, query.RunID)
		}
		result := projected.RunResult
		data.AcceptanceRetry = result.AcceptanceRetry
		data.Outcome = string(result.Outcome)
		data.GoalSatisfied = result.GoalSatisfied
		data.StopReason = string(result.StopReason)
		if result.Acceptance != nil {
			data.Acceptance = string(result.Acceptance.EffectiveState())
			data.RequestAcceptance = summarizeRequestAcceptance(result.Acceptance.RequestAcceptance)
		} else {
			data.Acceptance = string(team.AcceptanceNotConfigured)
		}
		if result.EvidenceManifest != nil {
			data.EvidenceRefs = evidenceRefs(result.EvidenceManifest)
		}
	}
	if explanation != nil && explanation.Verification != nil {
		data.Completion = string(explanation.Verification.Completion.Status)
	}
	return data, selected, tasks, nil
}

func InspectTask(ctx context.Context, query InspectQuery) (*Envelope, error) {
	if err := query.Validate(KindTask); err != nil {
		return nil, err
	}
	lineage, err := LoadLineage(ctx, query)
	if err != nil {
		return nil, err
	}
	selected, err := selectRun(lineage, query)
	if err != nil {
		return nil, err
	}
	tasks, err := team.ReplayTodoList(selected.taskEvents)
	if err != nil {
		return nil, fmt.Errorf("%w: replay tasks for run %q: %v", ErrIntegrity, query.RunID, err)
	}
	var matches []*team.TodoItem
	for _, item := range tasks {
		if item != nil && item.ID == query.TaskID {
			matches = append(matches, item)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%w: task %q in run %q", ErrNotFound, query.TaskID, query.RunID)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%w: task %q in run %q", ErrAmbiguous, query.TaskID, query.RunID)
	}

	explanation, err := auditverify.ExplainLineageRun(ctx, query.Workspace, query.RunID, selected.raw)
	if err != nil {
		return nil, classifyProjectionError(query.RunID, err)
	}
	data := projectTaskWithEvents(matches[0], query, runIndexedEvents(lineage, query))
	dispatches, err := runDispatches(ctx, tasks, lineage, query)
	if err != nil {
		return nil, err
	}
	data.Dispatches = taskDispatches(dispatches, query)
	stepEvents, err := team.StructuredStepProjectionEvents(selected.raw, selected.taskEvents)
	if err != nil {
		return nil, fmt.Errorf("%w: structured step scope: %v", ErrIntegrity, err)
	}
	stepRows, err := team.LoadStructuredStepReceipts(ctx, query.Workspace, stepEvents)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: structured step receipts: %v", ErrIntegrity, err)
	}
	data.StructuredSteps = []team.StructuredStepMetadata{}
	for _, row := range stepRows {
		if row.Receipt.TaskID == query.TaskID && (query.Attempt == 0 || row.Receipt.Attempt == query.Attempt) {
			data.StructuredSteps = append(data.StructuredSteps, row.Metadata())
		}
	}
	data.StructuredSteps = team.IncludeLegacyStructuredSteps(data.StructuredSteps, matches)
	if query.Attempt > 0 {
		data.StructuredSteps = slices.DeleteFunc(data.StructuredSteps, func(step team.StructuredStepMetadata) bool { return step.Attempt > 0 && step.Attempt != query.Attempt })
	}

	if query.Attempt > 0 && len(data.Attempts) == 0 && len(data.Dispatches) == 0 {
		return nil, fmt.Errorf("%w: attempt %d for task %q in run %q", ErrNotFound, query.Attempt, query.TaskID, query.RunID)
	}
	if explanation != nil {
		applyWinningAttempts(&data, explanation.AttemptHistory)
	}
	return envelope(KindTask, query, lineage.BranchID, data), nil
}

func selectRun(lineage Lineage, query InspectQuery) (selectedRun, error) {
	raw := make([]team.RunEvent, 0, len(lineage.Events))
	var runEvents []team.RunEvent
	for _, indexed := range lineage.Events {
		if query.SessionID == "" || indexed.Event.SessionID == query.SessionID {
			raw = append(raw, indexed.Event)
		}
		if indexed.Event.RunID != query.RunID {
			continue
		}
		if query.SessionID != "" && indexed.Event.SessionID != query.SessionID {
			continue
		}
		runEvents = append(runEvents, indexed.Event)
	}
	if len(runEvents) == 0 {
		return selectedRun{}, fmt.Errorf("%w: run %q", ErrNotFound, query.RunID)
	}

	sessions := make(map[string]struct{})
	for _, event := range runEvents {
		if event.SessionID != "" {
			sessions[event.SessionID] = struct{}{}
		}
	}
	if query.SessionID == "" && len(sessions) > 1 {
		return selectedRun{}, fmt.Errorf("%w: run %q appears in multiple sessions", ErrAmbiguous, query.RunID)
	}

	selected := selectedRun{raw: raw, runEvents: runEvents, terminalIndex: -1}
	selected.taskEvents = recoveryTaskEvents(raw, runEvents)
	for index := range raw {
		event := &raw[index]
		if event.RunID != query.RunID || event.Type != "run_finished" {
			continue
		}
		if query.SessionID != "" && event.SessionID != query.SessionID {
			continue
		}
		if selected.terminal != nil {
			return selectedRun{}, fmt.Errorf("%w: run %q has multiple terminal events", ErrIntegrity, query.RunID)
		}
		selected.terminal = event
		selected.terminalIndex = index
	}
	return selected, nil
}

// A result-only grant belongs to the recovery run, while its prior checkpoint
// belongs to the original work run. Include that task's earlier lineage for
// validated replay; keep the visible timeline restricted to the requested run.
func recoveryTaskEvents(raw, runEvents []team.RunEvent) []team.RunEvent {
	// Contract recovery rebinds tasks collectively, including retained source
	// results. Replay its complete ancestry while the timeline remains run-scoped.
	for index, event := range raw {
		if event.ID == runEvents[0].ID {
			if slices.ContainsFunc(raw[:index], func(event team.RunEvent) bool { return event.Type == string(team.EventContractRecovery) }) {
				return append(slices.Clone(raw[:index]), runEvents...)
			}
			break
		}
	}
	needed := make(map[string]bool)
	var sessionID string
	for _, event := range runEvents {
		if event.SessionID != "" {
			sessionID = event.SessionID
		}
		if event.TaskID == "" || event.Type != string(team.EventTaskProtocolIncomplete) {
			continue
		}
		var payload struct {
			Grant *team.ResultRepairGrant `json:"result_repair_grant"`
		}
		if jsonv2.Unmarshal(event.Payload, &payload) == nil && payload.Grant != nil && payload.Grant.Recovery != nil {
			needed[event.TaskID] = true
		}
	}
	if len(needed) == 0 {
		return runEvents
	}
	var replay []team.RunEvent
	for _, event := range raw {
		if event.ID == runEvents[0].ID {
			break
		}
		if needed[event.TaskID] && (sessionID == "" || event.SessionID == sessionID) {
			replay = append(replay, event)
		}
	}
	return append(replay, runEvents...)
}

func envelope(kind Kind, query InspectQuery, branchID string, data any) *Envelope {
	query.Workspace = ""
	query.BranchID = branchID
	return &Envelope{
		SchemaVersion: SchemaVersion,
		Kind:          kind,
		Query:         query,
		Integrity:     Integrity{EventChain: "verified", Projection: "consistent"},
		Data:          data,
		Diagnostics:   []Diagnostic{},
	}
}

func summarizeTasks(tasks []*team.TodoItem) TaskSummary {
	stats := team.SummarizeRunStats(tasks)
	return TaskSummary{Total: stats.TasksTotal, Done: stats.TasksDone, Unresolved: stats.TasksUnresolved}
}

func summarizeAttempts(tasks []*team.TodoItem, runID string) AttemptSummary {
	var summary AttemptSummary
	for _, item := range tasks {
		if item == nil {
			continue
		}
		for _, receipt := range item.ExecutionReceipts {
			if receipt.RunID != runID || receipt.TaskID != item.ID {
				continue
			}
			summary.Total++
			if receipt.ExitCode != nil && *receipt.ExitCode != 0 {
				summary.Failed++
			}
		}
	}
	return summary
}

func evidenceRefs(manifest *team.EvidenceManifest) []string {
	refs := appendOpaqueRef(nil, manifest.ManifestHash)
	for _, ref := range manifest.ArtifactRefs {
		refs = appendOpaqueRef(refs, ref.ID, ref.SHA256)
	}
	return normalizeRefs(refs)
}

func projectTask(item *team.TodoItem, query InspectQuery) TaskData {
	return projectTaskWithEvents(item, query, nil)
}

func projectTaskWithEvents(item *team.TodoItem, query InspectQuery, events []IndexedEvent) TaskData {
	data := TaskData{
		HufuBuild:         indexedRunBuild(events, query.RunID),
		RunID:             query.RunID,
		TaskID:            item.ID,
		Status:            string(item.Status),
		Phase:             string(item.Phase),
		AgentID:           item.Agent,
		ExecutionTarget:   item.ExecutionTarget.String(),
		ExecutionTopology: []string{},
		Attempts:          []AttemptData{},
		RecoveryState:     item.RecoveryState,
		ArtifactRefs:      []string{},
		ContextRefs:       []string{},
		MemoryRefs:        []string{},
		SideEffect:        string(item.SideEffect),
	}
	data.ResultCandidate = projectResultCandidate(item.ResultCandidate, query.Attempt)
	if data.RecoveryState != "" {
		attempt := recoveryAttempt(item)
		if query.Attempt > 0 && query.Attempt != attempt {
			data.RecoveryState = ""
		} else {
			data.Reconciliation = &ReconciliationData{Attempt: attempt, Source: "unknown"}
			for _, indexed := range events {
				event := indexed.Event
				if event.Type != "recovery_decision" || event.TaskID != item.ID || event.RunID != query.RunID || query.SessionID != "" && event.SessionID != query.SessionID {
					continue
				}
				var evidence struct {
					Decision string `json:"decision"`
					State    string `json:"recovery_state"`
					Source   string `json:"reconcile_source"`
					Attempt  int    `json:"attempt"`
					ExitCode *int   `json:"reconcile_exit_code"`
				}
				if json.Unmarshal(event.Payload, &evidence) != nil || evidence.Decision != "reconcile_observed" || evidence.State != data.RecoveryState || evidence.Attempt != attempt {
					continue
				}
				switch evidence.Source {
				case string(team.ReconcileSourceVerifySpec), string(team.ReconcileSourceReconcileTool), string(team.ReconcileSourceVerify), string(team.ReconcileSourceTaskOutput), string(team.ReconcileSourceNone):
					data.Reconciliation.Source = evidence.Source
					data.Reconciliation.ExitCode = evidence.ExitCode
				}
			}
		}
	}
	if binding := item.CatalogAction; binding != nil {
		data.CatalogAction = &CatalogActionData{
			ActionID: binding.ActionID, EntryHash: binding.EntryHash, ArgumentsHash: binding.ArgumentsHash,
			InvocationID: binding.InvocationID, ProposalIDs: append([]string(nil), binding.ProposalIDs...),
		}
	}
	for _, target := range item.ExecutionTopology {
		data.ExecutionTopology = append(data.ExecutionTopology, target.String())
	}
	if item.FailureEvent != nil {
		data.Failure = team.RedactedFailureEvent(item.FailureEvent)
		data.RetryDisposition = string(item.FailureEvent.RetryDisposition)
		data.FailureClass = string(item.FailureEvent.FailureClass)
		data.ReasonCode = item.FailureEvent.FailureType
	}
	data.Replans = taskReplans(events, query.RunID, item.ID)
	recovery := attemptRecoveryByReceipt(events)
	for _, receipt := range item.ExecutionReceipts {
		if receipt.RunID != query.RunID || receipt.TaskID != item.ID || query.Attempt > 0 && receipt.Attempt != query.Attempt {
			continue
		}
		attempt := AttemptData{
			WorkStopReason:     receipt.WorkStopReason,
			ToolLoop:           receipt.ToolLoop.Clone(),
			Recovery:           recovery[attemptReceiptKey(receipt.RunID, receipt.TaskID, receipt.Attempt, receipt.ModelExecutionID)],
			Attempt:            receipt.Attempt,
			ModelExecutionID:   receipt.ModelExecutionID,
			ProducerID:         receipt.ProducerID,
			Backend:            receipt.Backend,
			ExecutionTarget:    receiptExecutionTarget(findReceiptAnchor(events, receipt), receipt),
			ExitCode:           receipt.ExitCode,
			VerificationStatus: "not_run",
		}
		if receipt.VerifyResult != nil {
			attempt.VerificationRef = receipt.VerifyResult.Fingerprint
			if receipt.VerifyResult.ExitCode == 0 {
				attempt.VerificationStatus = "passed"
			} else {
				attempt.VerificationStatus = "failed"
			}
		}
		data.Attempts = append(data.Attempts, attempt)
		data.ArtifactRefs = appendOpaqueRef(data.ArtifactRefs, receipt.TranscriptRef)
		data.ArtifactRefs = appendOpaqueRef(data.ArtifactRefs, receipt.ProviderTranscriptRef)
	}
	if item.TypedResult != nil {
		if query.Attempt == 0 || item.TypedResult.Attempt == query.Attempt {
			data.KnowledgeCoverage = projectKnowledgeCoverage(item.TypedResult.KnowledgeCoverage)
		}
		for _, ref := range item.TypedResult.Artifacts {
			data.ArtifactRefs = appendOpaqueRef(data.ArtifactRefs, ref.ID, ref.SHA256)
		}
		if item.TypedResult.RawOutputRef != nil {
			data.ArtifactRefs = appendOpaqueRef(data.ArtifactRefs, item.TypedResult.RawOutputRef.ID, item.TypedResult.RawOutputRef.SHA256)
		}
	}
	for _, ref := range item.DecisionArtifacts {
		data.ArtifactRefs = appendOpaqueRef(data.ArtifactRefs, ref.ID, ref.SHA256)
	}
	for _, manifest := range item.ContextManifests {
		if query.Attempt > 0 && manifest.Attempt != query.Attempt {
			continue
		}
		for _, contextItem := range manifest.Items {
			data.ContextRefs = appendOpaqueRef(data.ContextRefs, strings.TrimPrefix(contextItem.ID, "context:"))
		}
	}
	for _, manifest := range item.MemoryManifests {
		if query.Attempt > 0 && manifest.Attempt != query.Attempt {
			continue
		}
		for _, memoryItem := range manifest.Items {
			data.MemoryRefs = appendOpaqueRef(data.MemoryRefs, memoryItem.ContextItemID)
		}
	}
	slices.SortFunc(data.Attempts, func(left, right AttemptData) int {
		if order := cmp.Compare(left.Attempt, right.Attempt); order != 0 {
			return order
		}
		return cmp.Compare(left.ModelExecutionID, right.ModelExecutionID)
	})
	data.ArtifactRefs = normalizeRefs(data.ArtifactRefs)
	data.ContextRefs = normalizeRefs(data.ContextRefs)
	data.MemoryRefs = normalizeRefs(data.MemoryRefs)
	return data
}

func applyWinningAttempts(data *TaskData, histories []auditverify.TaskAttemptHistory) {
	for _, history := range histories {
		if history.TaskID != data.TaskID {
			continue
		}
		for index := range data.Attempts {
			attempt := &data.Attempts[index]
			attempt.Winning = attempt.Attempt == history.Winning.Attempt &&
				attempt.ModelExecutionID == history.Winning.ModelExecutionID
		}
		return
	}
}

func appendOpaqueRef(refs []string, candidates ...string) []string {
	for _, candidate := range candidates {
		if candidate = safeOpaqueRef(candidate); candidate != "" {
			refs = append(refs, candidate)
			return refs
		}
	}
	return refs
}

func safeOpaqueRef(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || strings.ContainsAny(candidate, "/\\\r\n\t") {
		return ""
	}
	return candidate
}

func normalizeRefs(refs []string) []string {
	filtered := refs[:0]
	for _, ref := range refs {
		if ref = strings.TrimSpace(ref); ref != "" {
			filtered = append(filtered, ref)
		}
	}
	slices.Sort(filtered)
	return slices.Compact(filtered)
}

func classifyProjectionError(runID string, err error) error {
	if strings.Contains(err.Error(), "not found") {
		return fmt.Errorf("%w: run %q", ErrNotFound, runID)
	}
	return fmt.Errorf("%w: project run %q: %v", ErrIntegrity, runID, err)
}

func attemptReceiptKey(runID, taskID string, attempt int, modelExecutionID string) string {
	return fmt.Sprintf("%s\x1f%s\x1f%d\x1f%s", runID, taskID, attempt, modelExecutionID)
}

// taskReplans lists the strategy comparisons recorded for one task of a run.
func taskReplans(events []IndexedEvent, runID, taskID string) []ReplanData {
	runEvents := make([]team.RunEvent, 0, len(events))
	for _, event := range events {
		runEvents = append(runEvents, event.Event)
	}
	var out []ReplanData
	for _, payload := range team.StrategyChangeObservations(runEvents) {
		if payload.TaskID != taskID || payload.RunID != runID {
			continue
		}
		data := ReplanData{PreviousTaskID: payload.PreviousTaskID, Link: payload.Link, Mode: payload.Mode, Phase: payload.Phase, Attempt: payload.Attempt, MateriallyDifferent: payload.MateriallyDifferent}
		for _, dimension := range payload.ChangedDimensions {
			data.ChangedDimensions = append(data.ChangedDimensions, string(dimension))
		}
		for _, dimension := range payload.UnknownDimensions {
			data.UnknownDimensions = append(data.UnknownDimensions, string(dimension))
		}
		out = append(out, data)
	}
	return out
}

// attemptRecoveryByReceipt indexes recovery observations by the receipt
// identity of the attempt they describe.
func attemptRecoveryByReceipt(events []IndexedEvent) map[string]*AttemptRecoveryData {
	runEvents := make([]team.RunEvent, 0, len(events))
	for _, event := range events {
		runEvents = append(runEvents, event.Event)
	}
	out := map[string]*AttemptRecoveryData{}
	for _, observation := range team.RecoveryChangeObservations(runEvents) {
		data := &AttemptRecoveryData{
			Comparison: string(observation.Comparison), Reason: observation.Reason, PreviousAttempt: observation.PreviousAttempt,
			NotTracked: observation.NotTracked,
		}
		for _, dimension := range observation.ChangedDimensions {
			data.ChangedDimensions = append(data.ChangedDimensions, string(dimension))
		}
		for _, dimension := range observation.UnknownDimensions {
			data.UnknownDimensions = append(data.UnknownDimensions, string(dimension))
		}
		out[attemptReceiptKey(observation.RunID, observation.TaskID, observation.Attempt, observation.ModelExecutionID)] = data
	}
	return out
}

// runBuild reads only recorded identity; legacy runs remain unknown.
func runBuild(events []team.RunEvent, runID string) *buildinfo.Info {
	for _, event := range events {
		if event.RunID == runID && event.Type == string(team.EventRunStarted) {
			var payload team.LifecycleEventPayload
			if json.Unmarshal(event.Payload, &payload) == nil {
				return payload.HufuBuild
			}
		}
	}
	return nil
}
func indexedRunBuild(events []IndexedEvent, runID string) *buildinfo.Info {
	raw := make([]team.RunEvent, 0, len(events))
	for _, event := range events {
		raw = append(raw, event.Event)
	}
	return runBuild(raw, runID)
}
