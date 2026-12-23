package team

import (
	"cmp"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/buildinfo"
	"github.com/kjelly/hufu/internal/execution"
)

func pointerValueOrZero[T any](value *T) (zero T) {
	if value != nil {
		return *value
	}
	return zero
}

type todoReplayWorksetConflicts struct {
	taskIDs    map[string]struct{}
	worksetIDs map[string]struct{}
}

type todoReplayResult struct {
	tasks            []*TodoItem
	worksetReceipts  map[string]*WorksetExpansionReceipt
	worksetConflicts todoReplayWorksetConflicts
	projectionError  error
}

func newTodoReplayResult() todoReplayResult {
	return todoReplayResult{
		worksetConflicts: todoReplayWorksetConflicts{
			taskIDs:    make(map[string]struct{}),
			worksetIDs: make(map[string]struct{}),
		},
	}
}

func recordTodoReplayWorksetConflict(conflicts *todoReplayWorksetConflicts, taskID string, receipts ...*WorksetExpansionReceipt) {
	if taskID != "" {
		conflicts.taskIDs[taskID] = struct{}{}
	}
	for _, receipt := range receipts {
		if receipt != nil && receipt.WorksetID != "" {
			conflicts.worksetIDs[receipt.WorksetID] = struct{}{}
		}
	}
}

func todoReplayWorksetConflictError(conflicts todoReplayWorksetConflicts) error {
	if err := worksetReceiptConflictError(conflicts.worksetIDs); err != nil {
		return err
	}
	if len(conflicts.taskIDs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(conflicts.taskIDs))
	for id := range conflicts.taskIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return fmt.Errorf("conflicting workset receipts for runtime task %q", ids[0])
}

// ReduceToSessionData replays a sequence of RunEvents to reconstruct a SessionData projection.
func ReduceToSessionData(events []RunEvent) *SessionData {
	events = normalizeReplayEvents(events)
	session := newSessionAt("")
	builds := make(map[string]*buildinfo.Info)
	for _, e := range events {
		if e.Timestamp != "" {
			if session.CreatedAt == "" {
				session.CreatedAt = e.Timestamp
			}
			session.UpdatedAt = e.Timestamp
		}
		switch e.Type {
		case string(EventTaskCompleted), "objective_verifier_progress":
			var payload struct {
				VerifiedBoundProgressAt string `json:"verified_bound_progress_at"`
				ProgressedAt            string `json:"progressed_at"`
			}
			if json.Unmarshal(e.Payload, &payload) == nil {
				at := payload.VerifiedBoundProgressAt
				if e.Type == "objective_verifier_progress" {
					at = payload.ProgressedAt
				}
				progress, err := time.Parse(time.RFC3339Nano, at)
				previous, _ := time.Parse(time.RFC3339Nano, session.LastCriterionProgressAt)
				if err == nil && progress.After(previous) {
					session.LastCriterionProgressAt = at
				}
			}
		case string(EventTaskRemoved):
			var removed struct {
				TaskIDFloor int `json:"task_id_floor"`
			}
			if json.Unmarshal(e.Payload, &removed) == nil {
				session.WorkflowTaskIDFloor = max(session.WorkflowTaskIDFloor, removed.TaskIDFloor)
			}
		case string(EventArtifactReadCoverageObserved):
			if err := validateArtifactReadObservationEvent(e); err != nil {
				session.RecoveryRequired = true
				session.RecoveryReason = "invalid artifact read observation event"
			}
		case string(EventDecisionPrimitiveSettled):
			var payload decisionPrimitivePayload
			if err := validateDecisionPrimitiveEvent(e); err == nil && decodeStrictDecisionPayload(e.Payload, &payload) == nil {
				session.DecisionPrimitiveResults = append(session.DecisionPrimitiveResults, decisionPrimitiveRecord(e, payload))
			} else {
				session.RecoveryRequired = true
				session.RecoveryReason = "invalid decision primitive event"
			}
		case "run_started":
			var started LifecycleEventPayload
			if json.Unmarshal(e.Payload, &started) == nil {
				builds[e.RunID] = started.HufuBuild
			}
			if pending := session.PendingWrapUp; pending != nil && pending.RunID != "" && pending.RunID != e.RunID {
				session.PendingWrapUp = nil
			}
		case string(EventWorkflowStateChanged):
			reduceWorkflowStateChanged(session, e)
		case string(EventWorkflowCycleStarted):
			if payload, err := decodeWorkflowCycleStarted(e); err == nil {
				resetWorkflowCycleProjection(session, e.RunID, payload.TaskIDFloor)
				session.addEntryAt("user", payload.Request, e.Timestamp)
			}
		case string(EventContractRecovery):
			if plan, err := decodeContractRecovery(e); err == nil {
				applyContractRecoverySession(session, plan)
			}
		case string(EventDerivedForkCreated):
			if payload, err := decodeDerivedForkCreated(e); err == nil {
				resetDerivedForkProjection(session, e, payload)
			}
		case "acceptance_contract_modified":
			reduceAcceptanceContractModified(session, e)
		case "coordinator_continuation_checkpoint":
			reduceContinuationCheckpoint(session, e)
		case string(EventWrapUpPhase):
			var payload PendingWrapUp
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.RunID == e.RunID && payload.BranchID != "" {
				payload.EventDurable = true
				session.PendingWrapUp = &payload
			}
		case string(EventExecutionPolicySnapshot):
			// Execution-policy snapshots were introduced with the current
			// event-store schema. Older envelopes cannot establish the
			// immutable execution boundary: the authoritative lineage reader
			// deliberately ignores them, so replay must do the same.
			if e.SchemaVersion < eventStoreStrictSchemaVersion {
				continue
			}
			var snapshot ExecutionPolicySnapshot
			if err := json.Unmarshal(e.Payload, &snapshot); err == nil && validateExecutionPolicySnapshot(&snapshot) == nil {
				session.ExecutionPolicySnapshot = cloneExecutionPolicySnapshot(&snapshot)
			}
		case string(EventMediaInputAdmitted):
			snapshot, err := decodeMediaInputEvent(e)
			if err != nil {
				session.RecoveryRequired = true
				session.RecoveryReason = "invalid media input event"
			} else {
				session.MediaInputSnapshots = appendMediaInputSnapshot(session.MediaInputSnapshots, snapshot)
			}
		case string(EventRunInputsResolved):
			var snapshot RunInputSnapshot
			if err := json.Unmarshal(e.Payload, &snapshot); err == nil && ValidateRunInputSnapshot(&snapshot) == nil {
				session.RunInputSnapshots = appendRunInputSnapshot(session.RunInputSnapshots, snapshot)
				session.ActiveRunInputSnapshotID = snapshot.ID
			}
		case string(EventRuleRevisionSnapshotBound):
			reduceRuleRevisionSnapshotBound(session, e)
		case string(EventRuleRevisionNotified):
			reduceRuleRevisionNotified(session, e)
		case string(EventRuleRevisionDecision):
			reduceRuleRevisionDecision(session, e)
		case string(EventRuleRevisionRecompiled):
			reduceRuleRevisionRecompiled(session, e)
		case string(EventExecutionPolicySnapshotMigrated):
			var payload ExecutionPolicySnapshotMigratedPayload
			if err := json.Unmarshal(e.Payload, &payload); err == nil && validateExecutionPolicyCompatibilityMigrationPayload(payload) == nil {
				session.ExecutionPolicySnapshot = cloneExecutionPolicySnapshot(&payload.Snapshot)
			}
		case string(EventResourceLocked):
			var set LockedResourceSet
			if err := json.Unmarshal(e.Payload, &set); err == nil {
				session.RequiredResourceLockSet = &set
			}
		case "context_manifest":
			var manifest ContextInjectionManifest
			if err := json.Unmarshal(e.Payload, &manifest); err == nil && manifest.RequestID != "" {
				replaced := false
				for i := range session.CoordinatorContextManifests {
					if sameContextManifestIdentity(session.CoordinatorContextManifests[i], manifest) {
						session.CoordinatorContextManifests[i] = manifest
						replaced = true
						break
					}
				}
				if !replaced {
					session.CoordinatorContextManifests = append(session.CoordinatorContextManifests, manifest)
				}
			}
		case compactionGenerationEventType:
			var reference CompactionReference
			if err := json.Unmarshal(e.Payload, &reference); err == nil && reference.GenerationID != "" {
				seen := false
				for _, existing := range session.CompactionReferences {
					if existing.GenerationID == reference.GenerationID {
						seen = true
						break
					}
				}
				if !seen {
					session.CompactionReferences = append(session.CompactionReferences, reference)
				}
			}
		case compactionCheckpointEventType:
			var reference CompactionCheckpointReference
			if err := json.Unmarshal(e.Payload, &reference); err == nil && reference.CheckpointDigest != "" {
				seen := false
				for _, existing := range session.CompactionCheckpointReferences {
					if existing == reference {
						seen = true
						break
					}
				}
				if !seen {
					session.CompactionCheckpointReferences = append(session.CompactionCheckpointReferences, reference)
				}
			}
		case "user_message_added", "assistant_message_added":
			var payload struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Content != "" {
				role := payload.Role
				if role == "" {
					if strings.HasPrefix(e.Type, "user") {
						role = "user"
					} else {
						role = "assistant"
					}
				}
				session.AddEntry(role, payload.Content)
			}
		case "criterion_re_evaluated":
			var payload struct {
				After        []CriterionResult `json:"after"`
				Progress     TaskProgress      `json:"progress"`
				ProgressedAt string            `json:"progressed_at"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && len(payload.After) > 0 {
				session.CriterionResults = payload.After
				if payload.Progress == ProgressAdvanced {
					if payload.ProgressedAt != "" {
						session.LastCriterionProgressAt = payload.ProgressedAt
					} else if e.Timestamp != "" {
						// Older events did not include an explicit timestamp. The
						// event time remains a deterministic approximation only for
						// a recorded criterion advance.
						session.LastCriterionProgressAt = e.Timestamp
					}
				}
			}
		case "criterion_checkpoint_saved":
			var payload struct {
				Checkpoint CriterionCheckpoint `json:"checkpoint"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Checkpoint.CriterionID != "" {
				filtered := session.CriterionCheckpoints[:0]
				for _, checkpoint := range session.CriterionCheckpoints {
					if checkpoint.CriterionID != payload.Checkpoint.CriterionID {
						filtered = append(filtered, checkpoint)
					}
				}
				session.CriterionCheckpoints = append(filtered, payload.Checkpoint)
			}
		case "run_finished":
			var payload struct {
				AcceptanceRetry      *FinalAcceptanceRetryAssessment `json:"acceptance_retry,omitempty"`
				RunID                string                          `json:"run_id"`
				Outcome              RunOutcome                      `json:"outcome"`
				GoalSatisfied        bool                            `json:"goal_satisfied"`
				GoalMode             GoalMode                        `json:"goal_mode"`
				Response             string                          `json:"response"`
				Reason               string                          `json:"reason"`
				Warnings             []string                        `json:"warnings,omitempty"`
				StopReason           StopReason                      `json:"stop_reason"`
				ExitCode             int                             `json:"exit_code"`
				UnresolvedTasks      []TaskReference                 `json:"unresolved_tasks"`
				CompletedReview      bool                            `json:"completed_review,omitempty"`
				FindingsPresent      bool                            `json:"findings_present,omitempty"`
				FixedAndVerified     bool                            `json:"fixed_and_verified,omitempty"`
				AcceptanceAdvisory   bool                            `json:"acceptance_advisory,omitempty"`
				Acceptance           *AcceptanceResult               `json:"acceptance"`
				Worksets             []WorksetGroupState             `json:"worksets"`
				Stats                RunStats                        `json:"stats"`
				Metrics              RunMetrics                      `json:"metrics"`
				Telemetry            *RunTelemetry                   `json:"telemetry"`
				EvidenceManifest     *EvidenceManifest               `json:"evidence_manifest"`
				RunInputs            *RunInputSnapshot               `json:"run_inputs,omitempty"`
				RunInputOriginRunID  string                          `json:"run_input_origin_run_id,omitempty"`
				InputBoundAssertions []InputBoundAssertionSummary    `json:"input_bound_assertions,omitempty"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Outcome != "" {
				runID := payload.RunID
				if runID == "" {
					runID = e.RunID
				}
				if pending := session.PendingWrapUp; pending != nil && pending.RunID == runID && (e.BranchID == "" || pending.BranchID == e.BranchID) {
					session.PendingWrapUp = nil
				}
				session.RunResult = &RunResult{
					AcceptanceRetry: payload.AcceptanceRetry, HufuBuild: builds[e.RunID], RunID: runID, Outcome: payload.Outcome, GoalSatisfied: payload.GoalSatisfied,
					GoalMode: payload.GoalMode, Response: payload.Response, Reason: payload.Reason,
					Warnings:   slices.Clone(payload.Warnings),
					StopReason: payload.StopReason, ExitCode: payload.ExitCode,
					UnresolvedTasks: payload.UnresolvedTasks,
					CompletedReview: payload.CompletedReview, FindingsPresent: payload.FindingsPresent,
					FixedAndVerified: payload.FixedAndVerified, AcceptanceAdvisory: payload.AcceptanceAdvisory,
					Acceptance: payload.Acceptance, Stats: payload.Stats, Worksets: payload.Worksets,
					Metrics: payload.Metrics, Telemetry: payload.Telemetry, EvidenceManifest: payload.EvidenceManifest,
					RunInputs: CloneRunInputSnapshot(payload.RunInputs), RunInputOriginRunID: payload.RunInputOriginRunID, InputBoundAssertions: slices.Clone(payload.InputBoundAssertions),
				}
				session.WorksetStates = append([]WorksetGroupState(nil), payload.Worksets...)
			}
		case "diagnostic_packet":
			var payload struct {
				Packet DiagnosticPacket `json:"packet"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Packet.ID != "" {
				payload.Packet = normalizeDiagnosticPacket(payload.Packet)
				seen := false
				for _, existing := range session.DiagnosticPackets {
					if existing.ID == payload.Packet.ID {
						seen = true
						break
					}
				}
				if !seen {
					session.DiagnosticPackets = append(session.DiagnosticPackets, payload.Packet)
				}
			}
		case "plan_revision":
			var payload struct {
				Revision PlanRevision `json:"revision"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Revision.ID != "" {
				seen := false
				for _, existing := range session.PlanRevisions {
					if existing.ID == payload.Revision.ID {
						seen = true
						break
					}
				}
				if !seen {
					session.PlanRevisions = append(session.PlanRevisions, payload.Revision)
				}
			}
		case "plan_review":
			var payload struct {
				Review PlanReviewResult `json:"review"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Review.RevisionID != "" {
				updated := false
				for i := range session.PlanReviews {
					if session.PlanReviews[i].RevisionID == payload.Review.RevisionID {
						session.PlanReviews[i] = payload.Review
						updated = true
						break
					}
				}
				if !updated {
					session.PlanReviews = append(session.PlanReviews, payload.Review)
				}
			}
		case "request_contract_committed":
			var payload decisionEvent
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.DecisionID != "" && payload.ContractRef != "" && payload.ContractRevision > 0 {
				projection := RequestContractProjection{DecisionID: payload.DecisionID, TaskID: payload.TaskID, ContractRef: payload.ContractRef, ContractRevision: payload.ContractRevision, ContractArtifact: payload.ContractArtifact}
				updated := false
				for i := range session.RequestContractProjections {
					if session.RequestContractProjections[i].DecisionID == projection.DecisionID {
						session.RequestContractProjections[i] = projection
						updated = true
						break
					}
				}
				if !updated {
					session.RequestContractProjections = append(session.RequestContractProjections, projection)
				}
			}
		}
	}
	replay := reduceToTodoList(events)
	session.Tasks = replay.tasks
	if err := todoReplayWorksetConflictError(replay.worksetConflicts); err != nil {
		session.RecoveryRequired = true
		session.RecoveryReason = err.Error()
	}
	seenWorksets := make(map[string]struct{})
	for _, item := range session.Tasks {
		if item == nil || item.WorksetReceipt == nil {
			continue
		}
		id := item.WorksetReceipt.WorksetID
		if _, conflicted := replay.worksetConflicts.taskIDs[item.ID]; conflicted {
			continue
		}
		if _, conflicted := replay.worksetConflicts.worksetIDs[id]; conflicted {
			continue
		}
		if _, seen := seenWorksets[id]; seen {
			continue
		}
		seenWorksets[id] = struct{}{}
		session.WorksetReceipts = append(session.WorksetReceipts, *cloneWorksetReceipt(replay.worksetReceipts[id]))
	}
	if len(session.Tasks) > 0 {
		session.DelegationPhase = DelegationPhaseActive
	} else {
		session.DelegationPhase = DelegationPhaseInitialPending
	}
	grants, _, err := historicalResultGrantProjection(events)
	if err != nil {
		session.RecoveryRequired = true
		session.RecoveryReason = "invalid historical result grant lineage"
	} else {
		session.HistoricalResultGrants = grants
	}
	return session
}

// ReduceToTodoList replays a sequence of RunEvents to reconstruct a TodoItem slice projection.
func ReduceToTodoList(events []RunEvent) []*TodoItem {
	return reduceToTodoList(events).tasks
}

func applyExecutionCompatibilityReceiptBackends(item *TodoItem, migrations []ReceiptBackendMigration) {
	if item == nil || len(migrations) == 0 {
		return
	}
	for _, migration := range migrations {
		if strings.TrimSpace(migration.Backend) == "" {
			continue
		}
		if item.ExecutionReceipt != nil && sameReceiptMigrationIdentity(*item.ExecutionReceipt, migration) {
			item.ExecutionReceipt.Backend = migration.Backend
			item.ExecutionReceipt.SubagentProvider = ""
		}
		for index := range item.ExecutionReceipts {
			if sameReceiptMigrationIdentity(item.ExecutionReceipts[index], migration) {
				item.ExecutionReceipts[index].Backend = migration.Backend
				item.ExecutionReceipts[index].SubagentProvider = ""
			}
		}
	}
}

func sameReceiptMigrationIdentity(receipt ExecutionReceipt, migration ReceiptBackendMigration) bool {
	return receipt.RunID == migration.RunID && receipt.Attempt == migration.Attempt && receipt.ModelExecutionID == migration.ModelExecutionID
}

func reduceToTodoList(events []RunEvent) todoReplayResult {
	// The streaming reducer already enforces first-wins identities. Only a
	// cycle boundary needs the normalized slice for the reverse reset search;
	// ordinary task replay can avoid a second deduplication and event copy.
	hasCycle := slices.ContainsFunc(events, func(event RunEvent) bool {
		return event.Type == string(EventDerivedForkCreated) || event.Type == string(EventWorkflowCycleStarted)
	})
	if !hasCycle {
		return reduceTodoEventStream(slices.Values(events))
	}
	events = normalizeReplayEvents(events)
	// Keep ordinary replay's fast path: superseded cycles never need decoding.
	for i := len(events) - 1; i >= 0; i-- {
		reset := false
		if events[i].Type == string(EventDerivedForkCreated) {
			_, err := decodeDerivedForkCreated(events[i])
			reset = err == nil
		}
		if events[i].Type == string(EventWorkflowCycleStarted) {
			_, err := decodeWorkflowCycleStarted(events[i])
			reset = err == nil
		}
		if reset {
			events = events[i+1:]
			break
		}
	}
	return reduceTodoEventStream(slices.Values(events))
}

// reduceTodoEventStream is the same canonical projection for in-memory replay
// and bounded maintenance readers. Normalize identities before cycle boundaries
// so duplicate events cannot reset or reopen an occurrence.
func reduceTodoEventStream(events iter.Seq[RunEvent]) todoReplayResult {
	seenIDs := map[string]bool{}
	seenKeys := map[eventIdempotencyIdentity]bool{}
	taskMap := make(map[string]*TodoItem)
	var taskOrder []string
	result := newTodoReplayResult()
	receiptObservations := make(map[string]*WorksetExpansionReceipt)
	activeActions := make(map[string]string)
	collectionOrigins := make(map[string]*collectionOriginalEvent)
	payloadOrigins := make(map[string]payloadReconciliationEvents)
	// Only task_created establishes a durable occurrence contract. Older
	// snapshot-only histories begin with lifecycle events such as
	// task_completed; those events must retain their latest snapshot semantics
	// until a canonical creation occurrence is present.
	frozenContracts := make(map[string]bool)

	for e := range events {
		if e.ID != "" && seenIDs[e.ID] {
			continue
		}
		if e.ID != "" {
			seenIDs[e.ID] = true
		}
		if e.IdempotencyKey != "" {
			key := newEventIdempotencyIdentity(e.BranchID, e.IdempotencyKey)
			if seenKeys[key] {
				continue
			}
			seenKeys[key] = true
		}
		reset := false
		if e.Type == string(EventWorkflowCycleStarted) {
			_, err := decodeWorkflowCycleStarted(e)
			reset = err == nil
		}
		if e.Type == string(EventDerivedForkCreated) {
			_, err := decodeDerivedForkCreated(e)
			reset = err == nil
		}
		if reset {
			taskMap = make(map[string]*TodoItem)
			taskOrder = nil
			result = newTodoReplayResult()
			receiptObservations = make(map[string]*WorksetExpansionReceipt)
			frozenContracts = make(map[string]bool)
			activeActions = make(map[string]string)
			collectionOrigins = make(map[string]*collectionOriginalEvent)
			payloadOrigins = make(map[string]payloadReconciliationEvents)
			continue
		}
		if e.Type == "action_started" && e.TaskID != "" {
			var payload struct {
				ActionID string `json:"action_id"`
			}
			if json.Unmarshal(e.Payload, &payload) == nil && payload.ActionID != "" {
				activeActions[e.TaskID] = payload.ActionID
			}
			continue
		}
		if e.Type == string(EventContractRecovery) {
			if plan, err := decodeContractRecovery(e); err == nil {
				valid := true
				for _, patch := range plan.Tasks {
					if p := patch.Collection; p != nil && p.SourceOrigin != nil && validateCollectionOriginalRecord(p, collectionOrigins[p.SourceOrigin.EventID]) != nil {
						valid = false
						break
					}
				}
				if valid {
					_ = applyContractRecoveryTasks(taskMap, plan, effectiveEventBranchID(e))
				}
			}
			continue
		}
		if e.Type == string(EventTaskResultCollectionCheckpointed) {
			if payload, err := decodeResultCollectionEvent(e); err == nil {
				applyResultCollectionEvent(taskMap[e.TaskID], payload)
				if payload.Result != nil && payload.Result.StructuredPayload != nil {
					payloadOrigins[e.TaskID] = payloadReconciliationEvents{accepted: e}
				}
			}
			continue
		}
		if e.Type == string(EventTaskResultPayloadReconciled) {
			plan, err := decodeResultPayloadReconciliation(e)
			if err == nil {
				err = restoreReconciledPayload(taskMap[e.TaskID], payloadOrigins[e.TaskID], plan)
			}
			if err != nil && result.projectionError == nil {
				result.projectionError = fmt.Errorf("replay accepted payload reconciliation %s: %w", e.ID, err)
			}
			continue
		}
		if e.Type == string(EventTaskResultCandidate) {
			var candidate ResultCandidate
			if json.Unmarshal(e.Payload, &candidate) == nil && candidate.TaskID == e.TaskID {
				if item := taskMap[e.TaskID]; item != nil {
					item.ResultCandidate = cloneResultCandidate(&candidate)
				}
			}
			continue
		}
		if e.Type == "recovery_decision" && e.TaskID != "" {
			var payload struct {
				Decision   string             `json:"decision"`
				Resolution RecoveryResolution `json:"recovery_state"`
				Source     ReconcileSource    `json:"reconcile_source"`
				ExitCode   *int               `json:"reconcile_exit_code"`
				Attempt    int                `json:"attempt"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Decision == "reconcile_observed" {
				if item := taskMap[e.TaskID]; item != nil && payload.Attempt == reconcileAttempt(item) {
					result := ReconcileResult{Resolution: payload.Resolution, Source: payload.Source, ExitCode: payload.ExitCode}
					if result.validate() == nil {
						item.RecoveryState = string(result.Resolution)
					}
				}
			}
			continue
		}
		if e.Type == string(EventPrimaryDecisionAdmitted) {
			item, err := ProjectPrimaryDecisionOccurrence(e)
			if err != nil {
				continue
			}
			if existing := taskMap[item.ID]; existing == nil {
				taskOrder = append(taskOrder, item.ID)
			} else if IsPrimaryOccurrence(existing) && existing.RuntimeOccurrence.Generation >= item.RuntimeOccurrence.Generation {
				continue
			}
			taskMap[item.ID] = item
			frozenContracts[item.ID] = true
			continue
		}
		if e.Type == string(EventExecutionCompatibilityMigrated) && e.TaskID != "" {
			var payload ExecutionCompatibilityMigratedPayload
			if err := json.Unmarshal(e.Payload, &payload); err == nil && validateExecutionCompatibilityMigrationPayload(payload) == nil {
				item := taskMap[e.TaskID]
				if item == nil && payload.SourceKind == "session_snapshot" {
					var canonical TodoItem
					if err := json.Unmarshal(payload.CanonicalTask, &canonical); err == nil && canonical.ID == e.TaskID {
						item = &canonical
						taskMap[e.TaskID] = item
						taskOrder = append(taskOrder, e.TaskID)
					}
				}
				if item != nil {
					item.ExecutionTarget = payload.ExecutionTarget
					item.ExecutionTopology = cloneExecutionTopology(payload.ExecutionTopology)
					item.BackendBinding = cloneBackendBinding(payload.BackendBinding)
					applyExecutionCompatibilityReceiptBackends(item, payload.ReceiptBackends)
					materializeLegacyIdentityShadow(item)
				}
			}
			continue
		}
		if e.Type == string(EventExecutionTargetMigrated) && e.TaskID != "" {
			var payload ExecutionTargetMigratedPayload
			if err := json.Unmarshal(e.Payload, &payload); err == nil {
				if item := taskMap[e.TaskID]; item != nil {
					item.ExecutionTarget = payload.ExecutionTarget
					if len(payload.ExecutionTopology) == 0 {
						// Migration version 1 events written before topology
						// persistence are singleton occurrences. Keep them readable
						// while new events replay their complete ordered topology.
						item.ExecutionTopology = []execution.ExecutionTarget{payload.ExecutionTarget}
					} else {
						item.ExecutionTopology = cloneExecutionTopology(payload.ExecutionTopology)
					}
					item.BackendBinding = backendBindingFromProviderBinding(item.ProviderBinding, payload.ExecutionTarget)
					materializeLegacyIdentityShadow(item)
				}
			}
			continue
		}
		if e.Type == string(EventBackendSessionBound) && e.TaskID != "" {
			var payload BackendSessionBoundPayload
			if err := json.Unmarshal(e.Payload, &payload); err == nil {
				if item := taskMap[e.TaskID]; item != nil {
					if !payload.ExecutionTarget.IsZero() {
						item.ExecutionTarget = payload.ExecutionTarget
					}
					item.BackendBinding = &BackendBinding{
						Backend: payload.Backend, SessionID: payload.SessionID,
						ExecutionWorldID: payload.ExecutionWorldID, CWD: payload.CWD,
					}
					item.ProviderBinding = providerBindingFromBackendBinding(item.BackendBinding)
					materializeLegacyIdentityShadow(item)
				}
			}
			continue
		}
		if e.Type == "action_progress" && e.TaskID != "" {
			var payload struct {
				ActionProgress *ActionProgressObservation `json:"action_progress"`
			}
			if json.Unmarshal(e.Payload, &payload) == nil && payload.ActionProgress != nil {
				if item := taskMap[e.TaskID]; item != nil && item.Status == TaskInProgress {
					item.ActionProgress = replayActionProgress(item.ActionProgress, payload.ActionProgress, activeActions[e.TaskID])
				}
			}
			continue
		}
		if e.Type == "criterion_re_evaluated" && e.TaskID != "" {
			var payload struct {
				Progress         TaskProgress `json:"progress"`
				ProgressCriteria []string     `json:"progress_criteria"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Progress != "" {
				if item := taskMap[e.TaskID]; item != nil {
					item.Progress = payload.Progress
					item.ProgressCriteria = append([]string(nil), payload.ProgressCriteria...)
				}
			}
			continue
		}
		if e.Type == string(EventProviderSessionBound) && e.TaskID != "" {
			var payload ProviderSessionBoundPayload
			if err := json.Unmarshal(e.Payload, &payload); err == nil {
				if item := taskMap[e.TaskID]; item != nil {
					binding := cloneProviderBinding(item.ProviderBinding)
					if binding == nil {
						binding = &ProviderBinding{}
					}
					binding.Provider = payload.Provider
					binding.Protocol = payload.Protocol
					binding.SessionID = payload.SessionID
					binding.ExecutionWorldID = payload.ExecutionWorldID
					binding.CWD = payload.CWD
					item.ProviderBinding = binding
					materializeLegacyIdentityShadow(item)
				}
			}
			continue
		}
		if e.Type == "failure_fingerprint" {
			var payload struct {
				Fingerprint FailureFingerprint `json:"fingerprint"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err == nil && payload.Fingerprint.Digest != "" && e.TaskID != "" {
				item, exists := taskMap[e.TaskID]
				if !exists {
					item = &TodoItem{ID: e.TaskID, Status: TaskError, Agent: e.Actor}
					taskMap[e.TaskID] = item
					taskOrder = append(taskOrder, e.TaskID)
				}
				seen := false
				for i := range item.FailureFingerprints {
					existing := &item.FailureFingerprints[i]
					if existing.Digest == payload.Fingerprint.Digest {
						if existing.Occurrences < 1 {
							existing.Occurrences = 1
						}
						occurrences := payload.Fingerprint.Occurrences
						if occurrences < 1 {
							occurrences = 1
						}
						if occurrences > existing.Occurrences {
							existing.Occurrences = occurrences
						}
						seen = true
						break
					}
				}
				if !seen {
					if payload.Fingerprint.Occurrences < 1 {
						payload.Fingerprint.Occurrences = 1
					}
					item.FailureFingerprints = append(item.FailureFingerprints, payload.Fingerprint)
				}
			}
			continue
		}
		if e.Type == "artifact_created" {
			var payload struct {
				Artifact    ArtifactRef `json:"artifact"`
				Path        string      `json:"path"`
				Description string      `json:"description"`
				TaskID      string      `json:"task_id"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err != nil {
				continue
			}
			taskID := e.TaskID
			if taskID == "" {
				taskID = payload.TaskID
			}
			if taskID == "" {
				continue
			}
			item := taskMap[taskID]
			if item == nil {
				item = &TodoItem{ID: taskID, Status: TaskPending}
				taskMap[taskID] = item
				taskOrder = append(taskOrder, taskID)
			}
			artifact := payload.Artifact
			if artifact.Path == "" {
				artifact.Path, artifact.Description = payload.Path, payload.Description
			}
			if item.TypedResult == nil {
				item.TypedResult = &TaskResult{TaskID: taskID}
			}
			duplicate := false
			for _, existing := range item.TypedResult.Artifacts {
				if (artifact.ID != "" && existing.ID == artifact.ID) || (artifact.ID == "" && existing.Path == artifact.Path) {
					duplicate = true
					break
				}
			}
			if !duplicate && artifact.Path != "" {
				item.TypedResult.Artifacts = append(item.TypedResult.Artifacts, artifact)
			}
			continue
		}
		if e.Type == "task_removed" {
			taskID := e.TaskID
			if taskID == "" {
				var payload struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(e.Payload, &payload)
				taskID = payload.ID
			}
			if taskID != "" {
				if _, exists := taskMap[taskID]; exists {
					delete(taskMap, taskID)
					delete(frozenContracts, taskID)
					delete(activeActions, taskID)
					for i, id := range taskOrder {
						if id == taskID {
							taskOrder = append(taskOrder[:i], taskOrder[i+1:]...)
							break
						}
					}
				}
			}
			continue
		}
		if e.Type == string(EventTaskMediaBound) {
			continue
		}
		if !strings.HasPrefix(e.Type, "task_") {
			continue
		}

		var payload struct {
			ID                            string                      `json:"id"`
			Phase                         Phase                       `json:"phase"`
			Action                        *Action                     `json:"action"`
			ActionProgress                *ActionProgressObservation  `json:"action_progress"`
			ActionInputBindings           []ActionInputBinding        `json:"action_input_bindings"`
			RunInputSnapshotID            string                      `json:"run_input_snapshot_id"`
			RunInputSnapshotHash          string                      `json:"run_input_snapshot_hash"`
			MediaBinding                  *MediaTaskBinding           `json:"media_binding,omitempty"`
			MediaInputDigest              string                      `json:"media_input_digest,omitempty"`
			MaterializedActionPayloadHash string                      `json:"materialized_action_payload_hash"`
			BoundInputs                   map[string]string           `json:"bound_inputs"`
			PlanTaskID                    string                      `json:"plan_task_id"`
			PlanFirst                     *bool                       `json:"plan_first"`
			PlanID                        *string                     `json:"plan_id"`
			ContractID                    string                      `json:"contract_id"`
			ContractHash                  string                      `json:"contract_hash"`
			ContractRevision              int                         `json:"contract_revision"`
			Description                   string                      `json:"description"`
			Desc                          string                      `json:"desc"`
			Goal                          string                      `json:"goal"`
			Constraints                   string                      `json:"constraints"`
			Status                        string                      `json:"status"`
			Detail                        string                      `json:"detail"`
			CheckpointPause               *bool                       `json:"checkpoint_pause"`
			OccurrenceRevision            int                         `json:"occurrence_revision"`
			DispatchID                    string                      `json:"dispatch_id"`
			MaxRetries                    int                         `json:"max_retries"`
			Retries                       int                         `json:"retries"`
			Output                        string                      `json:"output"`
			OutputComplete                bool                        `json:"output_complete"`
			Summary                       string                      `json:"summary"`
			Agent                         string                      `json:"agent"`
			Model                         string                      `json:"model"`
			ModelTopology                 []string                    `json:"model_topology"`
			ExecutionTarget               execution.ExecutionTarget   `json:"execution_target"`
			ExecutionTopology             []execution.ExecutionTarget `json:"execution_topology"`
			Sidecar                       bool                        `json:"sidecar"`
			Summarize                     bool                        `json:"summarize"`
			OutputMode                    string                      `json:"output_mode"`
			ContextFiles                  []string                    `json:"context_files"`
			Requires                      []string                    `json:"requires"`
			Skills                        []string                    `json:"skills"`
			InjectedSkills                []string                    `json:"injected_skills"`
			LoadedSkills                  []string                    `json:"loaded_skills"`
			Source                        string                      `json:"source"`
			ParentID                      string                      `json:"parent_id"`
			DependsOn                     []string                    `json:"depends_on"`
			OrderAfter                    []string                    `json:"order_after"`
			OnFailure                     string                      `json:"on_failure"`
			OnFailureClasses              []TaskFailureClass          `json:"on_failure_classes"`
			Escalate                      bool                        `json:"escalate"`
			AdversarialVerify             int                         `json:"adversarial_verify"`
			Verify                        string                      `json:"verify"`
			VerifyMode                    string                      `json:"verify_mode"`
			VerifySpec                    *VerificationSpec           `json:"verify_spec"`
			VerifyResult                  *VerificationResult         `json:"verify_result"`
			WorksetBinding                *WorksetBinding             `json:"workset_binding"`
			WorksetReceipt                *WorksetExpansionReceipt    `json:"workset_receipt"`
			TypedResult                   *TaskResult                 `json:"typed_result"`
			ResultCandidate               *ResultCandidate            `json:"result_candidate"`
			ExecutionReceipt              *ExecutionReceipt           `json:"execution_receipt"`
			ExecutionReceipts             []ExecutionReceipt          `json:"execution_receipts"`
			Kind                          TaskKind                    `json:"kind"`
			Advances                      []string                    `json:"advances"`
			ExpectedStateChange           string                      `json:"expected_state_change"`
			Progress                      TaskProgress                `json:"progress"`
			ProgressCriteria              []string                    `json:"progress_criteria"`
			VerifiedBoundProgressAt       string                      `json:"verified_bound_progress_at"`
			FailureFingerprints           []FailureFingerprint        `json:"failure_fingerprints"`
			Execution                     ExecutionContract           `json:"execution"`
			Optional                      bool                        `json:"optional"`
			ResourceClaims                []string                    `json:"resource_claims"`
			EvidenceInventoryBinding      *EvidenceInventoryBinding   `json:"evidence_inventory_binding"`
			EvidenceFrom                  []string                    `json:"evidence_from"`
			Resources                     []ResourceClaim             `json:"resources"`
			RecoveryHypothesis            *RecoveryHypothesis         `json:"recovery_hypothesis"`
			SideEffect                    SideEffectClass             `json:"side_effect"`
			Recovery                      RecoveryPolicy              `json:"recovery"`
			ReconcileTool                 string                      `json:"reconcile_tool"`
			RecoveryState                 string                      `json:"recovery_state"`
			RuntimeError                  *ExecutionError             `json:"runtime_error"`
			Resolution                    *TaskResolution             `json:"resolution"`
			DiagnosticHints               []string                    `json:"diagnostic_hints"`
			LastOperation                 string                      `json:"last_operation"`
			DecisionProfile               string                      `json:"decision_profile"`
			DecisionOptions               []DecisionOption            `json:"decision_options"`
			DecisionAssumptions           []DecisionAssumption        `json:"decision_assumptions"`
			DecisionFacts                 map[string]any              `json:"decision_facts"`
			DecisionArtifacts             []ArtifactRef               `json:"decision_artifacts"`
			DecisionBaseRates             []BaseRateEvidence          `json:"decision_base_rates"`
			DecisionProvenance            []EvidenceProvenance        `json:"decision_provenance"`
			MemoryManifests               []MemoryInjectionManifest   `json:"memory_manifests"`
			ContextManifests              []ContextInjectionManifest  `json:"context_manifests"`
			ResetForRetry                 bool                        `json:"reset_for_retry"`
			ReleaseDeferredDispatch       bool                        `json:"release_deferred_dispatch"`
			SubagentProvider              string                      `json:"subagent_provider"`
			ProviderBinding               *ProviderBinding            `json:"provider_binding"`
			BackendBinding                *BackendBinding             `json:"backend_binding"`
			RemediationContext            *RemediationContext         `json:"remediation_context"`

			DynamicToolAuthorization *DynamicToolAuthorizationSnapshot `json:"dynamic_tool_authorization"`
			ResourceScopeSnapshot    *TaskResourceScopeSnapshot        `json:"resource_scope_snapshot"`
			ResultContract           *ResultContractRef                `json:"result_contract"`
			HistoricalResultBinding  *HistoricalResultTaskBinding      `json:"historical_result_binding"`
			DependencyResultView     *DependencyResultViewSpec         `json:"dependency_result_view,omitempty"`
			WorkerWorkspace          *WorkerWorkspacePolicy            `json:"worker_workspace"`
			WorkItem                 *WorkItemBinding                  `json:"work_item,omitempty"`
			ExecutionRoute           *ExecutionRouteBinding            `json:"execution_route"`
			CatalogAction            *CatalogActionBinding             `json:"catalog_action"`
		}
		_ = json.Unmarshal(e.Payload, &payload)

		taskID := e.TaskID
		if taskID == "" {
			taskID = payload.ID
		}
		if taskID == "" {
			continue
		}
		if payload.WorksetReceipt != nil {
			if observed, exists := receiptObservations[taskID]; exists {
				if !equivalentWorksetReceipts(observed, payload.WorksetReceipt) {
					recordTodoReplayWorksetConflict(&result.worksetConflicts, taskID, observed, payload.WorksetReceipt)
				}
			} else {
				receiptObservations[taskID] = cloneWorksetReceipt(payload.WorksetReceipt)
			}
		}

		desc := payload.Desc
		if desc == "" {
			desc = payload.Description
		}

		item, exists := taskMap[taskID]
		if payload.ReleaseDeferredDispatch && (!collectionDispatchDeferred(item, item) ||
			payload.Detail != collectionDispatchResumeDetail || payload.Retries != item.Retries) {
			continue
		}
		legacyOutput := legacyFailureOutputSource(e.Type, item, payload.Output, payload.OutputComplete)
		// Ordinary worker retries reopen a failed occurrence through a new
		// attempt-start transition. Decide before applying its projected lease.
		retryStart := isReplayRetryStart(item, e, payload.Status, payload.OccurrenceRevision, payload.DispatchID)
		var priorContract *TodoItem
		if exists && frozenContracts[taskID] {
			priorContract = cloneTodoItem(item)
		}
		failureEvent, hasFailureEvent := mergeFailureEventJSON(nil, e.Payload)
		if !exists {
			item = &TodoItem{
				ID:                   taskID,
				Phase:                payload.Phase,
				Action:               payload.Action,
				ActionProgress:       cloneActionProgress(payload.ActionProgress),
				ActionInputBindings:  append([]ActionInputBinding(nil), payload.ActionInputBindings...),
				RunInputSnapshotID:   payload.RunInputSnapshotID,
				RunInputSnapshotHash: payload.RunInputSnapshotHash,
				MediaBinding:         payload.MediaBinding.Clone(), MediaInputDigest: payload.MediaInputDigest,
				MaterializedActionPayloadHash: payload.MaterializedActionPayloadHash,
				BoundInputs:                   cloneStringMap(payload.BoundInputs),
				PlanTaskID:                    payload.PlanTaskID,
				PlanFirst:                     pointerValueOrZero(payload.PlanFirst),
				PlanID:                        pointerValueOrZero(payload.PlanID),
				ContractID:                    payload.ContractID,
				ContractHash:                  payload.ContractHash,
				ContractRevision:              payload.ContractRevision,
				Desc:                          desc,
				Goal:                          payload.Goal,
				Constraints:                   payload.Constraints,
				Status:                        TaskPending,
				CheckpointPause:               pointerValueOrZero(payload.CheckpointPause),
				OccurrenceRevision:            payload.OccurrenceRevision,
				DispatchID:                    payload.DispatchID,
				MaxRetries:                    payload.MaxRetries,
				Retries:                       payload.Retries,
				Agent:                         payload.Agent,
				Model:                         payload.Model,
				ModelTopology:                 cloneModelTopology(payload.ModelTopology),
				ExecutionTarget:               payload.ExecutionTarget,
				ExecutionTopology:             cloneExecutionTopology(payload.ExecutionTopology),
				Sidecar:                       payload.Sidecar,
				Summarize:                     payload.Summarize,
				OutputMode:                    payload.OutputMode,
				ContextFiles:                  append([]string(nil), payload.ContextFiles...),
				Requires:                      append([]string(nil), payload.Requires...),
				Skills:                        append([]string(nil), payload.Skills...),
				InjectedSkills:                append([]string(nil), payload.InjectedSkills...),
				LoadedSkills:                  append([]string(nil), payload.LoadedSkills...),
				Source:                        payload.Source,
				ParentID:                      payload.ParentID,
				DependsOn:                     payload.DependsOn,
				OrderAfter:                    payload.OrderAfter,
				OnFailure:                     payload.OnFailure,
				OnFailureClasses:              append([]TaskFailureClass(nil), payload.OnFailureClasses...),
				Escalate:                      payload.Escalate,
				AdversarialVerify:             payload.AdversarialVerify,
				Kind:                          payload.Kind,
				Advances:                      append([]string(nil), payload.Advances...),
				ExpectedStateChange:           payload.ExpectedStateChange,
				Progress:                      payload.Progress,
				ProgressCriteria:              append([]string(nil), payload.ProgressCriteria...),
				VerifiedBoundProgressAt:       payload.VerifiedBoundProgressAt,
				FailureFingerprints:           append([]FailureFingerprint(nil), payload.FailureFingerprints...),
				Execution:                     cloneExecutionContract(payload.Execution),
				Optional:                      payload.Optional,
				ResourceClaims:                append([]string(nil), payload.ResourceClaims...),
				EvidenceInventoryBinding:      payload.EvidenceInventoryBinding.clone(),
				EvidenceFrom:                  append([]string(nil), payload.EvidenceFrom...),
				Resources:                     append([]ResourceClaim(nil), payload.Resources...),
				RecoveryHypothesis:            cloneRecoveryHypothesis(payload.RecoveryHypothesis),
				SideEffect:                    payload.SideEffect,
				Recovery:                      payload.Recovery,
				ReconcileTool:                 payload.ReconcileTool,
				RecoveryState:                 payload.RecoveryState,
				RuntimeError:                  payload.RuntimeError,
				Resolution:                    payload.Resolution,
				DiagnosticHints:               append([]string(nil), payload.DiagnosticHints...),
				LastOperation:                 payload.LastOperation,
				DecisionProfile:               payload.DecisionProfile,
				DecisionOptions:               append([]DecisionOption(nil), payload.DecisionOptions...),
				DecisionAssumptions:           cloneDecisionAssumptions(payload.DecisionAssumptions),
				DecisionFacts:                 cloneDecisionFacts(payload.DecisionFacts),
				DecisionArtifacts:             append([]ArtifactRef(nil), payload.DecisionArtifacts...),
				DecisionBaseRates:             cloneBaseRateEvidence(payload.DecisionBaseRates),
				DecisionProvenance:            cloneEvidenceProvenance(payload.DecisionProvenance),
				TypedResult:                   payload.TypedResult,
				WorksetBinding:                cloneWorksetBinding(payload.WorksetBinding),
				WorksetReceipt:                cloneWorksetReceipt(payload.WorksetReceipt),
				DynamicToolAuthorization:      cloneDynamicToolAuthorizationSnapshot(payload.DynamicToolAuthorization),
				ResourceScopeSnapshot:         cloneTaskResourceScopeSnapshot(payload.ResourceScopeSnapshot),
				ResultContract:                payload.ResultContract.clone(),
				HistoricalResultBinding:       payload.HistoricalResultBinding.clone(),
				DependencyResultView:          payload.DependencyResultView.clone(),
				WorkerWorkspace:               payload.WorkerWorkspace.clone(),
				WorkItem:                      payload.WorkItem.clone(),
				ExecutionRoute:                payload.ExecutionRoute.clone(),
				CatalogAction:                 payload.CatalogAction.clone(),
				FailureEvent:                  failureEvent,
				SubagentProvider:              payload.SubagentProvider,
				ProviderBinding:               cloneProviderBinding(payload.ProviderBinding),
				BackendBinding:                cloneBackendBinding(payload.BackendBinding),
				RemediationContext:            cloneRemediationContext(payload.RemediationContext),
			}
			taskMap[taskID] = item
			taskOrder = append(taskOrder, taskID)
		}

		if desc != "" {
			item.Desc = desc
		}
		if observed := payload.ActionProgress; observed != nil {
			item.ActionProgress = replayActionProgress(item.ActionProgress, observed, activeActions[taskID])
		}
		if payload.Goal != "" {
			item.Goal = payload.Goal
		}
		if payload.Constraints != "" {
			item.Constraints = payload.Constraints
		}
		if payload.Phase != "" && e.Type != "task_failed" && e.Type != "task_blocked" && e.Type != "task_protocol_incomplete" && e.Type != "task_cancelled" {
			item.Phase = payload.Phase
		}
		if payload.Action != nil {
			item.Action = payload.Action
		}
		if len(payload.ActionInputBindings) > 0 {
			item.ActionInputBindings = append([]ActionInputBinding(nil), payload.ActionInputBindings...)
		}
		if payload.RunInputSnapshotID != "" {
			item.RunInputSnapshotID = payload.RunInputSnapshotID
			item.RunInputSnapshotHash = payload.RunInputSnapshotHash
			item.MaterializedActionPayloadHash = payload.MaterializedActionPayloadHash
			item.BoundInputs = cloneStringMap(payload.BoundInputs)
		}
		if payload.PlanTaskID != "" {
			item.PlanTaskID = payload.PlanTaskID
		}
		if payload.PlanFirst != nil {
			item.PlanFirst = *payload.PlanFirst
		}
		if payload.PlanID != nil {
			item.PlanID = *payload.PlanID
		}
		if payload.ContractID != "" {
			item.ContractID = payload.ContractID
		}
		if payload.ContractHash != "" {
			item.ContractHash = payload.ContractHash
		}
		if payload.ContractRevision != 0 {
			item.ContractRevision = payload.ContractRevision
		}
		if payload.Agent != "" {
			item.Agent = payload.Agent
		}
		if payload.CheckpointPause != nil {
			item.CheckpointPause = *payload.CheckpointPause
		}
		if payload.OccurrenceRevision > 0 {
			item.OccurrenceRevision = payload.OccurrenceRevision
			// An empty dispatch ID deliberately closes the previous worker lease.
			item.DispatchID = payload.DispatchID
		}
		if payload.Model != "" {
			item.Model = payload.Model
		}
		if payload.SubagentProvider != "" {
			item.SubagentProvider = payload.SubagentProvider
		}
		if payload.ProviderBinding != nil {
			item.ProviderBinding = cloneProviderBinding(payload.ProviderBinding)
		}
		if payload.BackendBinding != nil {
			item.BackendBinding = cloneBackendBinding(payload.BackendBinding)
		}
		if !payload.ExecutionTarget.IsZero() {
			item.ExecutionTarget = payload.ExecutionTarget
		}
		if len(item.ExecutionTopology) == 0 && payload.ExecutionTopology != nil {
			item.ExecutionTopology = cloneExecutionTopology(payload.ExecutionTopology)
		}
		if payload.RemediationContext != nil {
			item.RemediationContext = cloneRemediationContext(payload.RemediationContext)
		}
		// Creation establishes the topology. Later lifecycle events carry the
		// same field for projection parity, but may not overwrite it.
		if len(item.ModelTopology) == 0 && payload.ModelTopology != nil {
			item.ModelTopology = cloneModelTopology(payload.ModelTopology)
		}
		if len(payload.Skills) > 0 {
			item.Skills = append([]string(nil), payload.Skills...)
		}
		if len(payload.InjectedSkills) > 0 {
			item.InjectedSkills = append([]string(nil), payload.InjectedSkills...)
		}
		if len(payload.LoadedSkills) > 0 {
			item.LoadedSkills = append([]string(nil), payload.LoadedSkills...)
		}
		if payload.Source != "" {
			item.Source = payload.Source
		}
		if payload.ParentID != "" {
			item.ParentID = payload.ParentID
		}
		if len(payload.DependsOn) > 0 {
			item.DependsOn = payload.DependsOn
		}
		if len(payload.OrderAfter) > 0 {
			item.OrderAfter = payload.OrderAfter
		}
		if payload.OnFailure != "" {
			item.OnFailure = payload.OnFailure
		}
		if len(payload.OnFailureClasses) > 0 {
			item.OnFailureClasses = append([]TaskFailureClass(nil), payload.OnFailureClasses...)
		}
		if payload.Kind != "" {
			item.Kind = payload.Kind
		}
		if len(payload.Advances) > 0 {
			item.Advances = append([]string(nil), payload.Advances...)
		}
		if payload.ExpectedStateChange != "" {
			item.ExpectedStateChange = payload.ExpectedStateChange
		}
		if payload.Progress != "" {
			item.Progress = payload.Progress
			item.ProgressCriteria = append([]string(nil), payload.ProgressCriteria...)
		}
		if payload.VerifiedBoundProgressAt != "" {
			item.VerifiedBoundProgressAt = payload.VerifiedBoundProgressAt
		}
		if payload.MaxRetries != 0 {
			item.MaxRetries = payload.MaxRetries
		}
		if payload.Retries != 0 {
			item.Retries = payload.Retries
		}
		for _, fingerprint := range payload.FailureFingerprints {
			seen := false
			for i := range item.FailureFingerprints {
				existing := &item.FailureFingerprints[i]
				if existing.Digest == fingerprint.Digest {
					if existing.Occurrences < 1 {
						existing.Occurrences = 1
					}
					occurrences := fingerprint.Occurrences
					if occurrences < 1 {
						occurrences = 1
					}
					if occurrences > existing.Occurrences {
						existing.Occurrences = occurrences
					}
					seen = true
					break
				}
			}
			if !seen {
				if fingerprint.Occurrences < 1 {
					fingerprint.Occurrences = 1
				}
				item.FailureFingerprints = append(item.FailureFingerprints, fingerprint)
			}
		}
		if payload.Execution.Kind != "" || payload.Execution.AllowsReplay != nil || payload.Execution.RequiresResult || payload.Execution.RequiresVerification {
			item.Execution = cloneExecutionContract(payload.Execution)
		}
		if payload.SideEffect != "" {
			item.SideEffect = payload.SideEffect
		}
		if payload.Recovery != "" {
			item.Recovery = payload.Recovery
		}
		if payload.ReconcileTool != "" {
			item.ReconcileTool = payload.ReconcileTool
		}
		if payload.RecoveryState != "" {
			item.RecoveryState = payload.RecoveryState
		}
		if payload.RuntimeError != nil {
			item.RuntimeError = payload.RuntimeError
		}
		if payload.Resolution != nil {
			item.Resolution = payload.Resolution
		}
		if len(payload.DiagnosticHints) > 0 {
			item.DiagnosticHints = append([]string(nil), payload.DiagnosticHints...)
		}
		if payload.LastOperation != "" {
			item.LastOperation = payload.LastOperation
		}
		if payload.DecisionProfile != "" {
			item.DecisionProfile = payload.DecisionProfile
		}
		if payload.DecisionOptions != nil {
			item.DecisionOptions = append([]DecisionOption(nil), payload.DecisionOptions...)
		}
		if payload.DecisionAssumptions != nil {
			item.DecisionAssumptions = cloneDecisionAssumptions(payload.DecisionAssumptions)
		}
		if payload.DecisionFacts != nil {
			item.DecisionFacts = cloneDecisionFacts(payload.DecisionFacts)
		}
		if payload.DecisionArtifacts != nil {
			item.DecisionArtifacts = append([]ArtifactRef(nil), payload.DecisionArtifacts...)
		}
		if payload.DecisionBaseRates != nil {
			item.DecisionBaseRates = cloneBaseRateEvidence(payload.DecisionBaseRates)
		}
		if payload.DecisionProvenance != nil {
			item.DecisionProvenance = cloneEvidenceProvenance(payload.DecisionProvenance)
		}
		if payload.RecoveryHypothesis != nil {
			item.RecoveryHypothesis = cloneRecoveryHypothesis(payload.RecoveryHypothesis)
		}
		if payload.Verify != "" {
			item.Verify = payload.Verify
			item.VerifyMode = payload.VerifyMode
		}
		if payload.VerifySpec != nil {
			item.VerifySpec = cloneVerificationSpecPtr(payload.VerifySpec)
		}
		if payload.WorksetBinding != nil {
			item.WorksetBinding = cloneWorksetBinding(payload.WorksetBinding)
		}
		if payload.WorksetReceipt != nil {
			if item.WorksetReceipt != nil && !equivalentWorksetReceipts(item.WorksetReceipt, payload.WorksetReceipt) {
				recordTodoReplayWorksetConflict(&result.worksetConflicts, taskID, item.WorksetReceipt, payload.WorksetReceipt)
			} else {
				item.WorksetReceipt = cloneWorksetReceipt(payload.WorksetReceipt)
			}
		}
		if payload.DynamicToolAuthorization != nil {
			item.DynamicToolAuthorization = cloneDynamicToolAuthorizationSnapshot(payload.DynamicToolAuthorization)
		}
		if payload.ResourceScopeSnapshot != nil {
			item.ResourceScopeSnapshot = cloneTaskResourceScopeSnapshot(payload.ResourceScopeSnapshot)
		}
		if payload.ResultContract != nil {
			item.ResultContract = payload.ResultContract.clone()
		}
		if payload.HistoricalResultBinding != nil {
			item.HistoricalResultBinding = payload.HistoricalResultBinding.clone()
		}
		if payload.DependencyResultView != nil {
			item.DependencyResultView = payload.DependencyResultView.clone()
		}
		if payload.WorkerWorkspace != nil {
			item.WorkerWorkspace = payload.WorkerWorkspace.clone()
		}
		if payload.WorkItem != nil {
			item.WorkItem = payload.WorkItem.clone()
		}
		if payload.ExecutionRoute != nil {
			item.ExecutionRoute = payload.ExecutionRoute.clone()
		}
		if payload.CatalogAction != nil {
			item.CatalogAction = payload.CatalogAction.clone()
		}
		if payload.VerifyResult != nil {
			item.VerifyResult = payload.VerifyResult
		}
		if payload.ResultCandidate != nil {
			item.ResultCandidate = cloneResultCandidate(payload.ResultCandidate)
		}
		if payload.TypedResult != nil {
			item.TypedResult = cloneTaskResult(payload.TypedResult)
		}
		if payload.Detail != "" {
			item.Detail = payload.Detail
		}
		if hasFailureEvent {
			item.FailureEvent, _ = mergeFailureEventJSON(item.FailureEvent, e.Payload)
			// Older terminal task events may carry the fingerprint in the
			// canonical fingerprint list but omit it from the nested failure
			// payload. Preserve the invariant that the projected failure packet
			// identifies the same durable failure, rather than producing a
			// checkpoint/event-store divergence on restart.
			if item.FailureEvent != nil && item.FailureEvent.Fingerprint == "" && len(item.FailureFingerprints) > 0 {
				item.FailureEvent.Fingerprint = item.FailureFingerprints[len(item.FailureFingerprints)-1].Digest
			}
		}
		if len(payload.ExecutionReceipts) > 0 {
			item.ExecutionReceipts = mergeExecutionReceipts(item.ExecutionReceipts, payload.ExecutionReceipts)
		}
		if payload.ExecutionReceipt != nil {
			item.ExecutionReceipt = payload.ExecutionReceipt
			item.ExecutionReceipts = appendExecutionReceipt(item.ExecutionReceipts, *payload.ExecutionReceipt)
		}
		if len(payload.MemoryManifests) > 0 {
			item.MemoryManifests = payload.MemoryManifests
		}
		if len(payload.ContextManifests) > 0 {
			item.ContextManifests = mergeContextInjectionManifests(item.ContextManifests, payload.ContextManifests)
		}
		if priorContract != nil {
			// A lifecycle event is allowed to carry the complete projection for
			// parity, but it is not allowed to redefine an already-created
			// occurrence. PlanFirst/PlanID remain lifecycle-owned below.
			restoreTodoOccurrenceContract(item, priorContract)
		}
		materializeLegacyIdentityShadow(item)
		if e.Type == "task_created" {
			frozenContracts[taskID] = true
		}

		switch e.Type {
		case "task_created":
			if (!isReducerTerminalTaskStatus(item.Status) || payload.ResetForRetry || payload.ReleaseDeferredDispatch) && payload.Status != "" {
				item.Status = TaskStatus(payload.Status)
				if payload.ReleaseDeferredDispatch {
					setResumePendingProjection(item, payload.Detail, true)
				}
				if payload.ResetForRetry {
					item.ResultCandidate = nil
					item.Output = ""
					item.VerifyResult = nil
					item.RuntimeError = nil
					item.FailureEvent = nil
					item.RecoveryState = RecoveryStateNotStarted
					item.LastOperation = ""
					item.Progress = ProgressUnknown
					item.ProgressCriteria = nil
					item.StartedAt = time.Time{}
					item.EndedAt = time.Time{}
					item.ModelTime = 0
					item.ToolTime = 0
				}
			}
		case "task_started":
			if !isReducerTerminalTaskStatus(item.Status) || retryStart {
				item.Status = TaskInProgress
			}
		case "task_verifying":
			if !isReducerTerminalTaskStatus(item.Status) {
				item.Status = TaskVerifying
				if payload.Output != "" {
					item.Output = payload.Output
				}
			}
		case "task_planned":
			if !isReducerTerminalTaskStatus(item.Status) {
				item.Status = TaskPlanned
			}
		case "task_paused":
			if !isReducerTerminalTaskStatus(item.Status) {
				item.Status = TaskPaused
			}
		case "task_completed":
			item.Status = TaskDone
			// Older lifecycle snapshots omitted a cleared active failure. A
			// committed operator result repair proves that its submission stop
			// was released; the original failure remains in the event history.
			if !hasFailureEvent && completedOperatorResultRepair(item.ExecutionReceipt) {
				item.FailureEvent = nil
			}
			if payload.Output != "" {
				item.Output = payload.Output
			}
		case "task_failed":
			item.Status = TaskError
			if payload.Output != "" {
				item.Output = payload.Output
			}
			if item.Detail == "" && payload.Summary != "" {
				item.Detail = payload.Summary
			}
		case "task_cancelled":
			item.Status = TaskError
			if payload.Output != "" {
				item.Output = payload.Output
			}
			if item.Detail == "" && payload.Summary != "" {
				item.Detail = payload.Summary
			}
		case "task_skipped":
			item.Status = TaskSkipped
		case "task_blocked":
			item.Status = TaskBlocked
			if payload.Output != "" {
				item.Output = payload.Output
			}
			if item.Detail == "" && payload.Summary != "" {
				item.Detail = payload.Summary
			}
		case "task_protocol_incomplete":
			item.Status = TaskProtocolIncomplete
			if payload.Output != "" {
				item.Output = payload.Output
			}
			if item.Detail == "" && payload.Summary != "" {
				item.Detail = payload.Summary
			}
		case "task_reset":
			item.Status = TaskPending
		}
		restoreRedundantFailureOutput(legacyOutput, item)
		if e.Type == string(EventTaskCompleted) {
			if history, ok := payloadOrigins[e.TaskID]; ok {
				history.completed = e
				payloadOrigins[e.TaskID] = history
			}
			if _, record, err := collectionOriginalCompletion(e, item); err == nil {
				collectionOrigins[e.ID] = record
			}
		}
	}

	visibleReceipts := make([]*WorksetExpansionReceipt, 0, len(taskOrder))
	for _, id := range taskOrder {
		if item := taskMap[id]; item != nil && item.WorksetReceipt != nil {
			visibleReceipts = append(visibleReceipts, item.WorksetReceipt)
		}
	}
	receipts, projectedConflicts := collectWorksetReceipts(visibleReceipts)
	for id := range projectedConflicts {
		result.worksetConflicts.worksetIDs[id] = struct{}{}
	}
	for _, id := range taskOrder {
		item := taskMap[id]
		if item == nil {
			continue
		}
		if item.WorksetReceipt != nil {
			if _, conflicted := result.worksetConflicts.worksetIDs[item.WorksetReceipt.WorksetID]; conflicted {
				recordTodoReplayWorksetConflict(&result.worksetConflicts, item.ID, item.WorksetReceipt)
			}
		}
	}
	conflictErr := todoReplayWorksetConflictError(result.worksetConflicts)
	for _, id := range taskOrder {
		item := taskMap[id]
		if item == nil {
			continue
		}
		if _, conflicted := result.worksetConflicts.taskIDs[item.ID]; conflicted {
			item.Status = TaskError
			item.RuntimeError = &ExecutionError{
				Category: CategoryValidationFailed,
				Source:   "workset_receipt",
				Message:  conflictErr.Error(),
			}
		}
	}

	result.tasks = make([]*TodoItem, 0, len(taskOrder))
	for _, id := range taskOrder {
		result.tasks = append(result.tasks, taskMap[id])
	}
	result.worksetReceipts = receipts
	return result
}

// normalizeReplayEvents gives reducers deterministic duplicate semantics:
// the first occurrence of an event ID or branch-scoped idempotency key wins. Input
// order is retained because the hash chain is the authoritative ordering; an
// out-of-order slice remains replayable without allowing a late non-terminal
// transition to reopen a terminal task.
func normalizeReplayEvents(events []RunEvent) []RunEvent {
	if len(events) == 0 {
		return nil
	}
	result := make([]RunEvent, 0, len(events))
	seenIDs := make(map[string]struct{}, len(events))
	seenKeys := make(map[eventIdempotencyIdentity]struct{}, len(events))
	for _, event := range events {
		if event.ID != "" {
			if _, seen := seenIDs[event.ID]; seen {
				continue
			}
			seenIDs[event.ID] = struct{}{}
		}
		if event.IdempotencyKey != "" {
			identity := newEventIdempotencyIdentity(event.BranchID, event.IdempotencyKey)
			if _, seen := seenKeys[identity]; seen {
				continue
			}
			seenKeys[identity] = struct{}{}
		}
		result = append(result, event)
	}
	return result
}

func isReducerTerminalTaskStatus(status TaskStatus) bool {
	switch status {
	case TaskDone, TaskError, TaskSkipped, TaskBlocked, TaskProtocolIncomplete:
		return true
	default:
		return false
	}
}

func appendExecutionReceipt(receipts []ExecutionReceipt, receipt ExecutionReceipt) []ExecutionReceipt {
	for i, existing := range receipts {
		if sameExecutionReceiptProjection(existing, receipt) {
			// Task transition events carry progressively richer snapshots of one
			// receipt. The later event is authoritative for terminal fields such
			// as ExitCode, verification, handoff state, and repair provenance.
			// Keeping the first snapshot made replay disagree with the session checkpoint
			// and could make audit count a rejected attempt as successful.
			preserveResultCollection(&receipt, &existing)
			receipts[i] = receipt
			return receipts
		}
	}
	res := append(receipts, receipt)
	sortTaskExecutionReceipts(res)
	return res
}

func sortTaskExecutionReceipts(receipts []ExecutionReceipt) {
	slices.SortStableFunc(receipts, func(left, right ExecutionReceipt) int {
		if order := cmp.Compare(left.Attempt, right.Attempt); order != 0 {
			return order
		}
		return left.StartedAt.Compare(right.StartedAt)
	})
}

func sameExecutionReceiptProjection(left, right ExecutionReceipt) bool {
	// Keep replay identity identical to TodoList.SetExecutionReceipt. A single
	// retry attempt may contain multiple model executions (for example judge
	// candidates), so neither attempt number nor transcript alone is enough.
	return left.RunID == right.RunID &&
		left.TaskID == right.TaskID &&
		left.Attempt == right.Attempt &&
		left.ModelExecutionID == right.ModelExecutionID
}

func mergeExecutionReceipts(existing, incoming []ExecutionReceipt) []ExecutionReceipt {
	for _, receipt := range incoming {
		existing = appendExecutionReceipt(existing, receipt)
	}
	return existing
}
