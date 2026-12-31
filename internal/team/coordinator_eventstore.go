package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

// RecordSessionUserMessage commits the event before advancing the in-memory
// session projection. This is deliberately event-first: an append failure
// cannot leave conversation history ahead of its canonical replay source.
func RecordSessionUserMessage(session *SessionData, es *EventStore, content string) error {
	return recordSessionMessage(session, es, "user", content)
}

// RecordSessionAssistantMessage commits the event before advancing the
// in-memory session projection.
func RecordSessionAssistantMessage(session *SessionData, es *EventStore, content string) error {
	return recordSessionMessage(session, es, "assistant", content)
}

func recordSessionMessage(session *SessionData, es *EventStore, role, content string) error {
	if session == nil || strings.TrimSpace(content) == "" {
		return nil
	}
	if es != nil {
		payload, _ := json.Marshal(map[string]string{
			"role":    role,
			"content": utils.RedactSecrets(content),
		})
		eventType := EventAssistantMessageAdded
		if role == "user" {
			eventType = EventUserMessageAdded
		}
		durable, err := es.AppendPersisted(RunEvent{
			Type:    string(eventType),
			Actor:   role,
			Payload: payload,
		})
		if err != nil {
			log.Printf("warning: append %s event failed: %v", eventType, err)
			return fmt.Errorf("append %s event: %w", eventType, err)
		}
		session.addEntryAt(role, content, durable.Timestamp)
		return nil
	}
	session.AddEntry(role, content)
	return nil
}

func (c *Coordinator) addSessionUserMessage(content string) {
	if c == nil {
		return
	}
	if err := c.recordSessionMessage(content, "user"); err != nil {
		c.dualWriteFailures.Add(1)
	}
}

func (c *Coordinator) addSessionAssistantMessage(content string) {
	if c == nil {
		return
	}
	if err := c.recordSessionMessage(content, "assistant"); err != nil {
		c.dualWriteFailures.Add(1)
	}
}

func (c *Coordinator) recordSessionMessage(content, role string) error {
	if c == nil || strings.TrimSpace(content) == "" {
		return nil
	}
	if !c.hasDurableEventJournal() {
		return c.mutateSessionData(func(sd *SessionData) error { sd.AddEntry(role, content); return nil })
	}
	payload, err := json.Marshal(SessionMessageEventPayload{Role: role, Content: utils.RedactSecrets(content)})
	if err != nil {
		return fmt.Errorf("marshal %s message: %w", role, err)
	}
	eventType := EventAssistantMessageAdded
	if role == "user" {
		eventType = EventUserMessageAdded
	}
	durable, err := c.EventJournal().Append(context.Background(), RunEvent{Type: string(eventType), Actor: role, Payload: payload})
	if err != nil {
		return fmt.Errorf("append %s event: %w", eventType, err)
	}
	return c.mutateSessionData(func(sd *SessionData) error { sd.addEntryAt(role, content, durable.Timestamp); return nil })
}

// initEventStore initializes the EventStore on Coordinator.
func (c *Coordinator) initEventStore() {
	if c.session == nil || c.session.Workspace == "" {
		return
	}
	_ = c.mutateSessionData(func(*SessionData) error { return nil })
	runID := c.executionRunID
	if runID == "" {
		runID = fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	sessionID := filepath.Base(c.session.Workspace)
	es, err := NewEventStore(c.session.Workspace, runID, sessionID)
	if err != nil {
		log.Printf("warning: init event store failed: %v", err)
		c.markSessionRecovery("event-store initialization failed: " + utils.RedactSecrets(err.Error()))
		return
	}
	es.SetInvocationID(c.currentInvocationID())
	// NewEventStore's strict rescan already validates every persisted record and
	// restores the durable chain head. Do not replay the complete history a
	// second time through VerifyHashChain during coordinator startup.
	st, err := LoadSessionTree(c.session.Workspace)
	if err != nil {
		log.Printf("warning: load session tree failed: %v", err)
		c.markSessionRecovery("session-tree load failed: " + utils.RedactSecrets(err.Error()))
		_ = es.Close()
		return
	}
	activeBranch := "main"
	if c.freshSession.CompareAndSwap(true, false) {
		branch, branchErr := st.CreateRootBranch(fmt.Sprintf("session-%d", time.Now().UTC().UnixNano()))
		if branchErr != nil {
			log.Printf("warning: create fresh event-store branch failed: %v", branchErr)
			c.markSessionRecovery("fresh event-store branch creation failed: " + utils.RedactSecrets(branchErr.Error()))
			_ = es.Close()
			return
		}
		st.ActiveBranch = branch.ID
		if saveErr := SaveSessionTree(c.session.Workspace, st); saveErr != nil {
			log.Printf("warning: save fresh event-store branch failed: %v", saveErr)
			c.markSessionRecovery("fresh event-store branch save failed: " + utils.RedactSecrets(saveErr.Error()))
			_ = es.Close()
			return
		}
		activeBranch = branch.ID
	} else if st != nil && st.ActiveBranch != "" {
		activeBranch = st.ActiveBranch
	}
	es.SetBranchID(activeBranch)
	c.eventStore = es
	c.SetEventJournal(eventStoreJournal{store: es})
	if err := c.rebindDecisionJournalForInvocation(); err != nil {
		c.markSessionRecovery("decision journal rebind failed: " + utils.RedactSecrets(err.Error()))
		return
	}
	c.resetContextWindowTelemetrySummary()
	c.resetTeamActionProposals()
	var stepReceiptEvents []RunEvent
	// Hydrate the active branch during every normal startup. Pending terminal
	// reconciliation is a recovery concern and must not also replay telemetry.
	if events, readErr := es.ReadEvents(); readErr != nil {
		c.markSessionRecovery("event-store telemetry hydration read failed: " + utils.RedactSecrets(readErr.Error()))
	} else {
		branchEvents := FilterEventsForBranch(events, st, activeBranch)
		stepReceiptEvents = branchEvents
		if err := c.restoreProviderTokens(branchEvents); err != nil {
			c.markSessionRecovery("token ledger replay failed: " + utils.RedactSecrets(err.Error()))
		}
		c.hydrateDecisionPrimitiveResults(branchEvents)
		c.hydrateContextWindowTelemetry(branchEvents)
		c.rebuildTeamActionProposals(branchEvents)
		if c.costManager != nil {
			if costErr := c.costManager.Rehydrate(branchEvents); costErr != nil {
				c.markSessionRecovery("cost ledger replay failed: " + utils.RedactSecrets(costErr.Error()))
			}
		}
	}
	// Reconcile and validate the canonical event binding before publishing any
	// restored history to the coordinator/provider path.
	if compactionErr := c.reconcileCompactionState(context.Background(), activeBranch); compactionErr != nil {
		c.markCompactionRecovery(compactionErr)
	} else if compactionErr := c.restoreCanonicalCompactionForBranch(activeBranch); compactionErr != nil {
		c.markCompactionRecovery(compactionErr)
	}
	pending, reconciled := c.reconcilePendingTerminalCommit(st, activeBranch)
	if pending && !reconciled {
		// A pending terminal append is an admission barrier. Do not let the
		// general projection shadow repair overwrite its recovery state.
		return
	}
	c.hydrateEmittedEventKeys(st, activeBranch)
	c.checkCanonicalProjectionShadow(st, activeBranch)
	// A decision admission can reserve an ID durably before task_created.
	// Restore the reservation floor after rebuilding the live task list.
	if c.taskTracker != nil {
		c.taskTracker.TodoList().advanceIDFloor(workflowTaskIDHighWater(stepReceiptEvents))
	}
	c.repairMemoryLearningGaps(st, activeBranch)
	// A canonical projection rebuild can replace recovery metadata. Validate
	// receipt CAS after that rebuild so a new semantic integrity failure cannot
	// be cleared by replaying otherwise healthy journal rows.
	c.hydrateStructuredStepReceipts(stepReceiptEvents)
}

func (c *Coordinator) hydrateDecisionPrimitiveResults(events []RunEvent) {
	records, err := projectDecisionPrimitiveResults(events)
	if err != nil {
		c.markSessionRecovery("decision primitive hydration failed: " + utils.RedactSecrets(err.Error()))
		return
	}
	_ = c.mutateSessionData(func(sd *SessionData) error {
		sd.DecisionPrimitiveResults = records
		return nil
	})
}

// reconcilePendingTerminalCommit is the only restart repair for an uncertain
// terminal append. It accepts exactly one matching run_finished event from the
// active branch lineage, reduces that lineage, and then advances projections.
// A canonically aborted, zero-turn preflight can instead be settled as failed;
// all other missing terminal events retain the admission barrier. It never
// replays a terminal side effect.
func (c *Coordinator) reconcilePendingTerminalCommit(st *SessionTree, activeBranch string) (present, reconciled bool) {
	if c == nil || c.eventStore == nil {
		return false, false
	}
	var pending *PendingTerminalCommit
	var unrelatedRecovery bool
	c.viewSessionData(func(sd *SessionData) {
		if sd.PendingTerminalCommit != nil {
			copyPending := *sd.PendingTerminalCommit
			pending = &copyPending
			unrelatedRecovery = sd.RecoveryRequired && !terminalCommitRecoveryReason(sd.RecoveryReason)
		}
	})
	if pending == nil {
		return false, false
	}
	if unrelatedRecovery {
		return true, false
	}
	invalid := func(reason string) (bool, bool) {
		c.markTerminalRecoveryPending(reason, pending)
		return true, false
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		return invalid("pending terminal commit reconciliation read failed: " + utils.RedactSecrets(err.Error()))
	}
	lineage := FilterEventsForBranch(events, st, activeBranch)
	matchIndex, err := findPendingTerminalEvent(lineage, pending, activeBranch)
	if err != nil {
		return invalid(err.Error())
	}
	if matchIndex == -1 {
		event, recovered, err := c.recoverAbortedPreflightTerminal(lineage, pending)
		if err != nil {
			return invalid("aborted preflight terminal recovery failed: " + utils.RedactSecrets(err.Error()))
		}
		if !recovered {
			return invalid("pending terminal commit has no matching run_finished event")
		}
		matchIndex = len(lineage)
		lineage = append(lineage, event)
	}
	result, err := replayPendingTerminalResult(lineage, matchIndex, pending)
	if err != nil {
		return invalid(err.Error())
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		projectReconciledTerminal(sd, pending, result)
		return nil
	}); err != nil {
		return invalid("persist reconciled terminal result failed: " + utils.RedactSecrets(err.Error()))
	}
	if err := c.persistSession("persist reconciled terminal result"); err != nil {
		return invalid("persist reconciled terminal result failed: " + utils.RedactSecrets(err.Error()))
	}
	c.setLastRunResultInMemory(result)
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		c.taskTracker.TodoList().SetRunID(result.RunID)
	}
	c.reconcileTerminalStatusProjection(result)
	return true, true
}

// findPendingTerminalEvent is shared by recovery and its read-only preview.
// A missing event is left for startup's separate aborted-preflight check.
func findPendingTerminalEvent(lineage []RunEvent, pending *PendingTerminalCommit, activeBranch string) (int, error) {
	if strings.TrimSpace(pending.RunID) == "" || pending.IdempotencyKey != terminalFinishedIdempotencyKey(pending.RunID) || strings.TrimSpace(pending.BranchID) == "" {
		return -1, fmt.Errorf("pending terminal commit identity is incomplete or invalid")
	}
	if pending.BranchID != activeBranch {
		return -1, fmt.Errorf("pending terminal commit belongs to a different branch")
	}
	match := -1
	for index, event := range lineage {
		if event.Type != "run_finished" || event.RunID != pending.RunID || event.BranchID != pending.BranchID {
			continue
		}
		if event.IdempotencyKey != pending.IdempotencyKey {
			return -1, fmt.Errorf("pending terminal commit run_finished has a conflicting idempotency key")
		}
		if match != -1 {
			return -1, fmt.Errorf("pending terminal commit matched multiple run_finished events")
		}
		match = index
	}
	if match < 0 {
		return match, nil
	}
	if err := validateRunFinishedEventPayload(lineage[match]); err != nil {
		return -1, fmt.Errorf("pending terminal commit run_finished payload is invalid: %w", err)
	}
	for _, event := range lineage[match+1:] {
		if event.BranchID != pending.BranchID {
			continue
		}
		switch EventType(event.Type) {
		case EventRunStarted, EventRunFinished, EventWorkflowCycleStarted:
			return -1, fmt.Errorf("pending terminal commit has been superseded")
		}
	}
	return match, nil
}

func replayPendingTerminalResult(lineage []RunEvent, match int, pending *PendingTerminalCommit) (*RunResult, error) {
	projected := ReduceToSessionData(lineage[:match+1])
	if projected == nil || projected.RunResult == nil || projected.RunResult.RunID != pending.RunID {
		return nil, fmt.Errorf("pending terminal commit run_finished result identity is invalid")
	}
	return projected.RunResult, nil
}

func projectReconciledTerminal(session *SessionData, pending *PendingTerminalCommit, result *RunResult) {
	session.RunResult = result
	session.PendingTerminalCommit = nil
	session.RecoveryRequired = false
	session.RecoveryReason = ""
	clearPendingWrapUpForRun(session, pending.RunID, pending.BranchID)
}

func terminalCommitRecoveryReason(reason string) bool {
	return strings.HasPrefix(reason, "terminal persistence failure: ") ||
		strings.HasPrefix(reason, "terminal preparation wait exceeded: ") ||
		strings.HasPrefix(reason, "terminal commit wait exceeded: ") ||
		strings.HasPrefix(reason, "emergency terminal persistence unconfirmed: ") ||
		strings.HasPrefix(reason, "pending terminal commit ") ||
		strings.HasPrefix(reason, "aborted preflight terminal recovery failed: ") ||
		strings.HasPrefix(reason, "persist reconciled terminal result failed: ") ||
		reason == "invocation ended without a terminal result" ||
		reason == "deferred terminal finalization did not confirm run_finished"
}

// clearTerminalRecoveryAfterCommit advances only canonical projections after
// the matching run_finished event has been durably appended. Recovery is
// cleared only when the pending marker belongs to this exact run, idempotency
// key, and branch; unrelated recovery state remains an admission barrier.
func (c *Coordinator) clearTerminalRecoveryAfterCommit(result *RunResult, committed *PendingTerminalCommit) {
	if c == nil || result == nil || committed == nil {
		return
	}
	store := c.SessionStore()
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	c.terminalLifecycleMu.Lock()
	if c.terminalLifecycleRunID != committed.RunID {
		c.terminalLifecycleMu.Unlock()
		return
	}
	if c.sessionData == nil {
		c.sessionData = NewSession()
	}
	if pending := c.sessionData.PendingTerminalCommit; pending != nil &&
		pending.RunID == committed.RunID &&
		pending.IdempotencyKey == committed.IdempotencyKey &&
		pending.BranchID == committed.BranchID &&
		(!c.sessionData.RecoveryRequired || terminalCommitRecoveryReason(c.sessionData.RecoveryReason)) {
		c.sessionData.PendingTerminalCommit = nil
		c.sessionData.RecoveryRequired = false
		c.sessionData.RecoveryReason = ""
	}
	clearPendingWrapUpForRun(c.sessionData, committed.RunID, committed.BranchID)
	// The event is now canonical, so publishing this detached snapshot into the
	// session projection is event-first and safe even when no recovery marker
	// was present.
	c.sessionData.RunResult = result
	c.terminalLifecycleMu.Unlock()
	if c.session != nil && c.session.Workspace != "" {
		if err := store.SaveSession(c.session.Workspace, c.sessionData); err != nil {
			log.Printf("warning: persist canonical terminal projection failed: %v", err)
		}
	}
}

func clearPendingWrapUpForRun(session *SessionData, runID, branchID string) {
	if pending := session.PendingWrapUp; pending != nil && pending.RunID == runID && pending.BranchID == branchID {
		session.PendingWrapUp = nil
	}
}

func (c *Coordinator) markSessionRecovery(reason string) {
	if c == nil {
		return
	}
	if err := c.mutateSessionData(func(sd *SessionData) error {
		sd.RecoveryRequired = true
		sd.RecoveryReason = reason
		return nil
	}); err == nil {
		_ = c.persistSession("persist recovery state")
	}
}

func (c *Coordinator) checkCanonicalProjectionShadow(st *SessionTree, activeBranch string) {
	if c == nil || c.eventStore == nil {
		return
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		c.markSessionRecovery("event-store read failed: " + utils.RedactSecrets(err.Error()))
		return
	}
	lineage, err := ProjectValidatedEventsForBranch(events, st, activeBranch)
	if err != nil {
		c.markSessionRecovery("canonical branch replay rejected: " + utils.RedactSecrets(err.Error()))
		return
	}
	if _, err := c.eventStore.validateHistoricalResultGrantProjection(context.Background(), lineage); err != nil {
		c.markSessionRecovery("canonical historical result grants rejected: " + utils.RedactSecrets(err.Error()))
		return
	}
	if !hasCurrentCanonicalProjectionEvents(lineage) {
		var hasCheckpointGrant bool
		c.viewSessionData(func(sd *SessionData) { hasCheckpointGrant = sd.HistoricalResultGrants != nil })
		if hasCheckpointGrant {
			c.markSessionRecovery("checkpoint historical result grant has no canonical event")
		}
		return
	}
	if _, err := executionPolicySnapshotFromEvents(lineage); err != nil {
		c.markSessionRecovery("canonical execution policy replay rejected: " + utils.RedactSecrets(err.Error()))
		return
	}

	replayedSD := ReduceToSessionData(lineage)
	var grantsMismatch bool
	c.viewSessionData(func(sd *SessionData) {
		grantsMismatch = sd.WorkflowCycleID == replayedSD.WorkflowCycleID && sd.HistoricalResultGrants != nil &&
			!reflect.DeepEqual(sd.HistoricalResultGrants, replayedSD.HistoricalResultGrants)
	})
	if grantsMismatch {
		c.markSessionRecovery("checkpoint historical result grant differs from its canonical cycle")
		return
	}
	replayedTasks, err := ReplayTodoList(lineage)
	if err != nil {
		c.markSessionRecovery("canonical execution replay rejected: " + utils.RedactSecrets(err.Error()))
		return
	}
	if st != nil {
		if branch := st.GetBranch(activeBranch); branch != nil {
			restoreLegacyCollectionEvidence(replayedTasks, branch.State.TaskPlan)
		}
	}

	var emptyProjection bool
	c.viewSessionData(func(sd *SessionData) {
		emptyProjection = len(sd.Entries) == 0 && len(sd.Tasks) == 0 && sd.ExecutionPolicySnapshot == nil
	})
	if emptyProjection {
		c.replaceCanonicalProjection(replayedSD, replayedTasks)
		c.applyLiveTaskProjection(replayedTasks)
		prof := c.ExecutionProfile()
		if !prof.DisableHistoricalMemory {
			c.hydrateConversationHistoryFromSessionData()
		}
		if c.initialContextWithheld() {
			c.conversationHistoryMu.Lock()
			c.conversationHistory = nil
			c.conversationHistorySourceCounts = nil
			c.conversationHistorySourceRanges = nil
			c.conversationHistorySourceOffset = 0
			c.conversationHistoryNextSourceIndex = 0
			c.conversationHistoryMu.Unlock()
		}
		_ = c.persistSession("persist rebuilt canonical projection")
		_ = c.emitEvent("projection_rebuilt", "coordinator", "", map[string]string{"source": "event_store", "status": "rebuilt"})
		return
	}

	var comparisonErr error
	var liveTasks []*TodoItem
	c.viewSessionData(func(sd *SessionData) {
		comparisonErr = CompareCanonicalProjection(sd, lineage)
		liveTasks = append([]*TodoItem(nil), sd.Tasks...)
	})
	if comparisonErr == nil {
		c.clearMatchedProjectionRecovery(lineage, replayedSD)
		if len(liveTasks) > 0 && (c.taskTracker == nil || len(c.taskTracker.TodoList().Items()) == 0) {
			c.applyLiveTaskProjection(liveTasks)
		}
		_ = c.emitEvent("projection_rebuilt", "coordinator", "", map[string]string{"source": "event_store", "status": "matched"})
		_ = c.persistSession("persist matched canonical projection")
		return
	}

	var recoverable bool
	c.viewSessionData(func(sd *SessionData) {
		recoverable = isProjectionPrefixOrRecoverable(sd, replayedSD, replayedTasks)
	})
	if recoverable {
		c.replaceCanonicalProjection(replayedSD, replayedTasks)
		c.applyLiveTaskProjection(replayedTasks)
		prof := c.ExecutionProfile()
		if !prof.DisableHistoricalMemory {
			c.hydrateConversationHistoryFromSessionData()
		}
		if c.initialContextWithheld() {
			c.conversationHistoryMu.Lock()
			c.conversationHistory = nil
			c.conversationHistorySourceCounts = nil
			c.conversationHistorySourceRanges = nil
			c.conversationHistorySourceOffset = 0
			c.conversationHistoryNextSourceIndex = 0
			c.conversationHistoryMu.Unlock()
		}
		_ = c.persistSession("persist repaired canonical projection")
		_ = c.emitEvent("projection_rebuilt", "coordinator", "", map[string]string{"source": "event_store", "status": "repaired"})
		return
	}

	reason := "event-store projection mismatch: " + utils.RedactSecrets(comparisonErr.Error())
	_ = c.mutateSessionData(func(sd *SessionData) error {
		sd.RecoveryRequired = true
		sd.RecoveryReason = reason
		return nil
	})
	_ = c.emitEvent("projection_mismatch", "coordinator", "", map[string]string{"reason": reason})
	if saveErr := c.persistSession("persist projection mismatch"); saveErr != nil {
		_ = c.emitEvent("projection_write_failed", "coordinator", "", map[string]string{"reason": utils.RedactSecrets(saveErr.Error())})
	}
}

// replaceCanonicalProjection updates only the session projection. Its callers
// rebuild task and conversation projections after releasing sessionMu, because
// those operations may re-enter checkpointing paths that also acquire it.
func (c *Coordinator) replaceCanonicalProjection(replayedSD *SessionData, replayedTasks []*TodoItem) {
	if replayedSD == nil {
		return
	}
	var liveDerived *DerivedForkRef
	c.viewSessionData(func(sd *SessionData) { liveDerived = cloneDerivedForkRef(sd.DerivedFork) })
	derivedChanged := !sameDerivedForkLineage(liveDerived, replayedSD.DerivedFork)
	cycleChanged := c.workflowCycleID() != replayedSD.WorkflowCycleID || derivedChanged
	_ = c.mutateSessionData(func(sd *SessionData) error {
		if derivedChanged {
			carryWorkspaceSessionState(replayedSD, sd)
			*sd = *replayedSD
		}
		sd.WorkflowCycleID, sd.WorkflowTaskIDFloor = replayedSD.WorkflowCycleID, replayedSD.WorkflowTaskIDFloor
		sd.DerivedFork = cloneDerivedForkRef(replayedSD.DerivedFork)
		sd.HistoricalResultGrants = cloneHistoricalGrantCycleRef(replayedSD.HistoricalResultGrants)
		sd.WorkflowState, sd.PhaseResults, sd.RetryState = replayedSD.WorkflowState, replayedSD.PhaseResults, replayedSD.RetryState
		if cycleChanged {
			sd.RunResult, sd.ContinuationCheckpoint = replayedSD.RunResult, replayedSD.ContinuationCheckpoint
			sd.DiagnosticPackets, sd.PlanRevisions, sd.PlanReviews = replayedSD.DiagnosticPackets, replayedSD.PlanRevisions, replayedSD.PlanReviews
		}
		sd.ExecutionPolicySnapshot = cloneExecutionPolicySnapshot(replayedSD.ExecutionPolicySnapshot)
		// Run inputs are compared by the shadow check, so a repair must
		// replace them too or every start reports the same mismatch again.
		sd.RunInputSnapshots = append([]RunInputSnapshot(nil), replayedSD.RunInputSnapshots...)
		sd.MediaInputSnapshots = cloneMediaInputSnapshots(replayedSD.MediaInputSnapshots)
		sd.ActiveRunInputSnapshotID = replayedSD.ActiveRunInputSnapshotID
		sd.RuleRevisionSnapshots = cloneInvocationRuleSnapshots(replayedSD.RuleRevisionSnapshots)
		sd.ActiveRuleSnapshotID = replayedSD.ActiveRuleSnapshotID
		sd.RuleRevisionNotifications = cloneRuleRevisionNotifications(replayedSD.RuleRevisionNotifications)
		sd.Entries = replayedSD.Entries
		sd.Tasks = replayedTasks
		sd.WorksetReceipts = append([]WorksetExpansionReceipt(nil), replayedSD.WorksetReceipts...)
		sd.WorksetStates = append([]WorksetGroupState(nil), replayedSD.WorksetStates...)
		sd.RecoveryRequired = replayedSD.RecoveryRequired
		sd.RecoveryReason = replayedSD.RecoveryReason
		if replayedSD.PendingWrapUp == nil {
			sd.PendingWrapUp = nil
		} else {
			sd.PendingWrapUp = new(*replayedSD.PendingWrapUp)
		}
		sd.CriterionResults = replayedSD.CriterionResults
		sd.CriterionCheckpoints = replayedSD.CriterionCheckpoints
		sd.LastCriterionProgressAt = replayedSD.LastCriterionProgressAt
		if len(replayedTasks) > 0 {
			sd.DelegationPhase = DelegationPhaseActive
		} else if replayedSD.DelegationPhase != "" {
			sd.DelegationPhase = replayedSD.DelegationPhase
		}
		return nil
	})
	if cycleChanged {
		c.SetTaskCache(newDefaultTaskCache(taskCacheDependenciesFor(c)))
		if c.phaseWorkflow != nil {
			if err := c.phaseWorkflow.restore(replayedSD.WorkflowState, replayedSD.PhaseResults, "", replayedSD.RetryState); err != nil {
				c.markSessionRecovery(err.Error())
			}
		}
	}
}

func isProjectionPrefixOrRecoverable(live, replayedSD *SessionData, replayedTasks []*TodoItem) bool {
	if live == nil || replayedSD == nil {
		return false
	}
	if !sameDerivedForkLineage(live.DerivedFork, replayedSD.DerivedFork) {
		return false // Native fork recovery owns this cross-lineage reset.
	}
	// The event journal is canonical. It may safely repair a missing or stale
	// checkpoint snapshot only when it actually contains a valid policy; a
	// checkpoint-only policy is unsafe because it cannot prove the policy was
	// durably admitted before any recorded task.
	if live.ExecutionPolicySnapshot != nil && replayedSD.ExecutionPolicySnapshot == nil {
		return false
	}
	if replayedSD.ExecutionPolicySnapshot != nil {
		if err := validateExecutionPolicySnapshot(replayedSD.ExecutionPolicySnapshot); err != nil {
			return false
		}
	}
	if len(live.Entries) > len(replayedSD.Entries) {
		return false
	}
	for i := range live.Entries {
		if live.Entries[i].Role != replayedSD.Entries[i].Role || live.Entries[i].Content != replayedSD.Entries[i].Content {
			return false
		}
	}
	if live.WorkflowCycleID != replayedSD.WorkflowCycleID && replayedSD.WorkflowCycleID != "" {
		// A crash after a durable cycle boundary may leave the previous
		// cycle's checkpoint behind. Only terminal tasks below the recorded
		// high-water mark can be replaced by that boundary.
		if live.PendingWrapUp != nil {
			return false
		}
		for _, task := range live.Tasks {
			if task == nil || isInterruptedStatus(task.Status) {
				return false
			}
			var id int
			if _, err := fmt.Sscanf(task.ID, "%d", &id); err == nil && id > replayedSD.WorkflowTaskIDFloor {
				return false
			}
		}
		return true
	}
	if live.HistoricalResultGrants != nil && !reflect.DeepEqual(live.HistoricalResultGrants, replayedSD.HistoricalResultGrants) {
		return false
	}
	if len(live.Tasks) > len(replayedTasks) {
		return false
	}
	for i := range live.Tasks {
		if err := compareSingleTaskProjection(live.Tasks[i], replayedTasks[i]); err != nil {
			return false
		}
	}
	// A checkpoint that claims a wrap-up event which is absent or different in
	// the canonical lineage cannot be repaired by deleting the checkpoint. In
	// contrast, a missing checkpoint may safely be advanced from a durable
	// wrap_up_phase event.
	if live.PendingWrapUp != nil && !reflect.DeepEqual(live.PendingWrapUp, replayedSD.PendingWrapUp) {
		return false
	}
	return true
}

// hydrateEmittedEventKeys restores idempotency state after a process
// restart. Without this, the first checkpoint after resume re-emits every
// previously persisted transition despite the event already being present.
func (c *Coordinator) hydrateEmittedEventKeys(branchOpts ...any) {
	if c == nil || c.eventStore == nil {
		return
	}
	var st *SessionTree
	activeBranch := "main"
	for _, opt := range branchOpts {
		switch v := opt.(type) {
		case *SessionTree:
			st = v
		case string:
			if v != "" {
				activeBranch = v
			}
		}
	}
	if st != nil && st.ActiveBranch != "" && len(branchOpts) == 1 {
		activeBranch = st.ActiveBranch
	}
	events, err := c.eventStore.ReadEvents()
	if err != nil {
		log.Printf("warning: hydrate event idempotency state failed: %v", err)
		c.dualWriteFailures.Add(1)
		return
	}
	lineage := FilterEventsForBranch(events, st, activeBranch)
	c.eventOnceMu.Lock()
	if c.emittedTaskTransitions == nil {
		c.emittedTaskTransitions = make(map[string]bool)
	}
	for _, event := range lineage {
		if event.IdempotencyKey != "" {
			c.emittedTaskTransitions[event.IdempotencyKey] = true
		}
		if key := taskCreationCheckpointKey(event); key != "" {
			c.emittedTaskTransitions[key] = true
		}
	}
	c.eventOnceMu.Unlock()
	// A process can crash after the durable event append and before the SQLite
	// projection commit. Reapplying memory events at startup is safe because the
	// reducer transaction uses the same durable idempotency key.
	for _, event := range lineage {
		switch event.Type {
		case "memory_retrieved", "memory_usage_recorded", "memory_outcome_recorded":
			c.reduceMemoryEvent(event)
		}
	}
}

// emitEventOnce appends an event at most once for a durable idempotency key.
// The same key set is hydrated from the event log at startup and is shared by
// task transitions, artifacts, and memory learning events.
func (c *Coordinator) emitEventOnce(idempotencyKey string, event RunEvent) (bool, error) {
	if c == nil || c.eventStore == nil {
		return false, nil
	}
	if idempotencyKey == "" {
		return false, errors.New("emit event once: empty idempotency key")
	}
	var durable RunEvent
	committed := false
	c.eventOnceMu.Lock()
	defer func() {
		c.eventOnceMu.Unlock()
		if committed {
			c.reportHistoricalResult(durable)
		}
	}()
	if c.emittedTaskTransitions == nil {
		c.emittedTaskTransitions = make(map[string]bool)
	}
	if c.emittedTaskTransitions[idempotencyKey] {
		return false, nil
	}
	event.IdempotencyKey = idempotencyKey
	var err error
	durable, err = c.eventStore.AppendPersisted(event)
	if err != nil {
		c.recordLearningGap(event, err)
		return false, err
	}
	c.emittedTaskTransitions[idempotencyKey] = true
	committed = true
	return true, nil
}

// emitEvent logs a RunEvent to the coordinator's eventStore if initialized.
func (c *Coordinator) emitEvent(eventType, actor, taskID string, payload interface{}) error {
	if c == nil || c.eventStore == nil {
		return nil
	}
	var rawPayload json.RawMessage
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal event payload: %w", err)
	}
	// Pass the marshaled payload through directly; AppendPersisted performs
	// proper JSON-aware redaction (utils.RedactJSON) before persisting. Text
	// redaction here would both duplicate that pass and miss escaped secrets.
	rawPayload = json.RawMessage(data)
	if IsTerminalEvent(eventType) && IsEmptyPayload(rawPayload) {
		err := fmt.Errorf("terminal event %q produced empty payload after marshal", eventType)
		log.Printf("error: dual-write event emit failed for type %s: %v", eventType, err)
		c.dualWriteFailures.Add(1)
		return err
	}
	event := RunEvent{
		Type:    eventType,
		Actor:   actor,
		TaskID:  taskID,
		Payload: rawPayload,
	}
	if _, err := c.eventStore.AppendPersisted(event); err != nil {
		log.Printf("warning: dual-write event emit failed for type %s: %v", eventType, err)
		c.recordLearningGap(event, err)
		return err
	}
	return nil
}

func (c *Coordinator) emitTaskEventsFromCheckpoint(tasks []*TodoItem) error {
	if c == nil || c.eventStore == nil {
		return nil
	}
	c.eventOnceMu.Lock()
	if c.emittedTaskTransitions == nil {
		c.emittedTaskTransitions = make(map[string]bool)
	}
	c.eventOnceMu.Unlock()

	for _, item := range tasks {
		if item == nil || c.isModelFanoutLeaf(item.ID) {
			continue
		}
		eventType, err := taskTransitionEventType(item)
		if err != nil {
			return err
		}
		if eventType == "" {
			continue
		}

		transitionKey := taskTransitionEventKey(item)
		c.eventOnceMu.Lock()
		alreadyEmitted := c.emittedTaskTransitions[transitionKey]
		if eventType == string(EventTaskCreated) && c.emittedTaskTransitions[fmt.Sprintf("%s:%s:%d", item.ID, TaskPending, item.Retries)] {
			// Canonical creation is already durable. Metadata such as failure
			// fingerprints must not backfill a second creation before the real
			// failure transition commits; that would redefine the occurrence.
			alreadyEmitted = true
		}
		c.eventOnceMu.Unlock()

		if alreadyEmitted {
			// The task transition may already be durable while its artifact
			// side-event was lost. Revisit artifact emission on every checkpoint
			// so a transient append failure is retryable.
			c.emitArtifactEvents(item)
			if isMemoryOutcomeTerminalEvent(eventType) {
				c.recordMemoryOutcomeForTask(item, eventType)
			}
			continue
		}

		payload := c.taskTransitionPayloadWithCoordinator(item)
		data, err := json.Marshal(payload)
		if err != nil {
			c.dualWriteFailures.Add(1)
			return fmt.Errorf("marshal canonical task event for %s (%s): %w", item.ID, eventType, err)
		}
		rawPayload := json.RawMessage(data)
		if IsTerminalEvent(eventType) && IsEmptyPayload(rawPayload) {
			c.dualWriteFailures.Add(1)
			return fmt.Errorf("canonical task event for %s (%s) has an empty payload", item.ID, eventType)
		}

		if _, err := c.emitEventOnce(transitionKey, RunEvent{
			Type:    eventType,
			Actor:   item.Agent,
			TaskID:  item.ID,
			Payload: rawPayload,
		}); err != nil {
			return fmt.Errorf("append canonical task event for %s (%s): %w", item.ID, eventType, err)
		}

		c.emitArtifactEvents(item)
		if isMemoryOutcomeTerminalEvent(eventType) {
			c.recordMemoryOutcomeForTask(item, eventType)
		}
	}
	return nil
}

// CommitTaskTransition is the event-first transition boundary for task
// lifecycle states that have an EventStore representation. It appends the
// complete, redacted projection payload before changing TodoList; a crash
// after append and before checkpoint is therefore recoverable by replay.
//
// Verification, receipts, and typed results should be installed on TodoList
// before a terminal call so their values are carried by the same transition.
// Lifecycle snapshots and action observations share a lock through durable
// append and live publication, so neither can overwrite the other's projection.
func (c *Coordinator) CommitTaskTransition(ctx context.Context, taskID string, expected, next TaskStatus, detail, output string, metadata map[string]interface{}) error {
	return c.commitTaskTransition(ctx, taskID, &expected, 0, next, detail, output, metadata)
}

// A nil expected status selects the current state inside the projection lock.
// Explicit callers retain compare-and-swap semantics; cancellation and worker
// finalization using FromCurrent cannot race between reading and committing.
func (c *Coordinator) commitTaskTransition(ctx context.Context, taskID string, expected *TaskStatus, revision int, next TaskStatus, detail, output string, metadata map[string]interface{}) error {
	for _, key := range []string{"media_binding", "media_input_digest"} {
		if _, override := metadata[key]; override {
			return fmt.Errorf("task media inputs are immutable")
		}
	}
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return fmt.Errorf("commit task transition: task tracker is unavailable")
	}
	var durable RunEvent
	c.taskProjectionMu.Lock()
	defer func() {
		// Append and live publication stay atomic with respect to other task
		// projections. Advisory I/O runs only after releasing that boundary.
		c.taskProjectionMu.Unlock()
		if durable.ID != "" {
			c.refreshBeliefs(&durable)
		}
	}()
	controller := c.occurrenceController(taskID)
	controller.projectionMu.Lock()
	defer controller.projectionMu.Unlock()
	current := todoItemByID(c.taskTracker.TodoList().Items(), taskID)
	if current == nil {
		return fmt.Errorf("commit task transition: task %s not found", taskID)
	}
	if expected != nil && current.Status != *expected {
		return fmt.Errorf("commit task transition: task %s expected %s, got %s", taskID, *expected, current.Status)
	}
	if revision > 0 && current.OccurrenceRevision != revision {
		return errTaskResultStale
	}
	resetForResume, repairGrant, modeErr := c.validateTaskTransitionMode(ctx, current, next, metadata)
	if modeErr != nil {
		return modeErr
	}
	if next == TaskDone {
		if err := c.validateSuccessfulTaskTransition(ctx, taskID); err != nil {
			return err
		}
	}
	projected := *current
	if repairGrant != nil {
		receipt := cloneExecutionReceipt(current.ExecutionReceipt)
		if receipt.RepairProvenance == nil {
			receipt.RepairProvenance = &RepairProvenance{Attempted: true, FailureReason: repairGrant.Recovery.OriginalReason, RepairAttempts: repairGrant.AfterAttempts}
		}
		if repairableSourceSubmission(current) {
			// The original blocked event retains the source classification.
			// Only an authenticated grant may reclassify it, which bounds any
			// model turn by the existing single schema correction.
			receipt.WorkSubmissionFailure = RepairFailureInvalidSchema
			receipt.RepairProvenance.FailureReason = RepairFailureInvalidSchema
		}
		receipt.RepairProvenance.OperatorGrants = append(receipt.RepairProvenance.OperatorGrants, *repairGrant)
		projected.ExecutionReceipt = &receipt
		// The previous blocked transition remains in the journal. This grant
		// reopens only its submission; it is no longer an active human stop.
		projected.FailureEvent = nil
		projected.RuntimeError = nil
	}
	// Every lifecycle projection invalidates the prior worker lease. A retry,
	// checkpoint pause, or terminal decision must not be overwritten by a late
	// result from the worker that observed the old projection.
	projected.OccurrenceRevision = current.OccurrenceRevision + 1
	if projected.OccurrenceRevision <= 0 {
		projected.OccurrenceRevision = 1
	}
	projected.DispatchID = ""
	if repairGrant != nil {
		applyCollectionRepairGrant(&projected, current, repairGrant)
	}

	if resetForResume {
		release, _ := metadata["release_deferred_dispatch"].(bool)
		setResumePendingProjection(&projected, detail, release)
	} else {
		projected.Status = next
		if detail != "" {
			projected.Detail = detail
		}
		if output != "" {
			projected.Output = output
		}
	}
	if fe, ok := metadata["failure_event"].(*FailureEventPayload); ok && fe != nil {
		projected.FailureEvent = fe
	}
	if remediation, ok := metadata["remediation_context"].(*RemediationContext); ok && remediation != nil {
		projected.RemediationContext = redactedRemediationContext(remediation)
	}
	if fo, ok := metadata["failure_output"].(string); ok && fo != "" {
		projected.Output = fo
	}
	planLifecycleChanged := false
	if planFirst, ok := metadata["plan_first"].(bool); ok {
		projected.PlanFirst = planFirst
		planLifecycleChanged = true
	}
	if planID, ok := metadata["plan_id"].(string); ok {
		projected.PlanID = planID
		planLifecycleChanged = true
	}
	if checkpointPause, ok := metadata["checkpoint_pause"].(bool); ok {
		projected.CheckpointPause = checkpointPause
	}
	// Lifecycle timestamps are part of the projection, not a side effect of the
	// TodoList setter this boundary replaced. Stamping them here keeps task
	// duration reporting identical for every transition path.
	stampTaskLifecycleTimes(&projected)
	if eventTypeForTaskStatus(next) == "" {
		return fmt.Errorf("commit task transition: unsupported task status %s", next)
	}
	if c.hasDurableEventJournal() && !c.isModelFanoutLeaf(taskID) {
		event, err := c.appendTaskTransitionWithBoundProgress(ctx, current, &projected, metadata)
		if err != nil {
			return err
		}
		durable = event
	}
	if err := c.taskTracker.TodoList().TryApplyProjectedItem(&projected); err != nil {
		return fmt.Errorf("apply task transition after durable append: %w", err)
	}
	c.revokeTaskOccurrenceLocked(taskID, controller)
	if !resetForResume {
		c.recordCommittedMemoryOutcome(&projected)
	}
	if planLifecycleChanged {
		if err := c.taskTracker.TodoList().SetPlanLifecycle(taskID, projected.PlanFirst, projected.PlanID); err != nil {
			return fmt.Errorf("apply task plan lifecycle after durable append: %w", err)
		}
	}
	return nil
}

func (c *Coordinator) appendTaskTransitionWithBoundProgress(ctx context.Context, current, projected *TodoItem, metadata map[string]any) (RunEvent, error) {
	if _, override := metadata["verified_bound_progress_at"]; override {
		return RunEvent{}, fmt.Errorf("verified bound progress is runtime owned")
	}
	receipt := verifiedBoundProgressReceipt(current, projected)
	if receipt == nil || receipt.RunID != coordinatorRuntimeRunID(c) {
		return c.appendTaskTransition(ctx, projected, metadata)
	}
	projected.VerifiedBoundProgressAt = time.Now().UTC().Format(time.RFC3339Nano)
	event, err := c.appendTaskTransition(ctx, projected, metadata)
	if err == nil {
		if receipt.Usage != nil {
			c.recordAttemptUsage(projected.ID, receipt.Attempt, *receipt.Usage)
		}
		c.resetNoProgressAt(projected.VerifiedBoundProgressAt)
	}
	return event, err
}

func (c *Coordinator) validateSuccessfulTaskTransition(ctx context.Context, taskID string) error {
	attempt := c.currentTaskAttempt(taskID)
	if attempt < 1 {
		attempt = c.taskAttempt(taskID)
	}
	if err := c.validateRequiredEvidenceDelivery(ctx, taskID, attempt); err != nil {
		return fmt.Errorf("commit task transition: %w", err)
	}
	if discipline := c.disciplineFor(taskID); discipline != nil {
		discipline.mu.Lock()
		stopped := discipline.stopped
		discipline.mu.Unlock()
		if stopped {
			return fmt.Errorf("commit task transition: decision discipline stopped task %s; successful terminalization is forbidden", taskID)
		}
	}
	return nil
}

// stampTaskLifecycleTimes applies the start/end timestamps a status transition
// implies. It mirrors TodoList.TryUpdateStatusAndOutput so a projected
// transition and a direct one agree on when a task started and ended.
func stampTaskLifecycleTimes(projected *TodoItem) {
	if projected == nil {
		return
	}
	switch projected.Status {
	case TaskInProgress:
		if projected.StartedAt.IsZero() {
			projected.StartedAt = time.Now()
		}
	case TaskDone, TaskError, TaskBlocked, TaskSkipped:
		if projected.EndedAt.IsZero() {
			projected.EndedAt = time.Now()
		}
	}
}

// commitTaskPlanLifecycle persists the plan-first lifecycle metadata through
// the same event-first boundary as status transitions. The projection is
// updated only after the event append succeeds, so approval cannot leave a
// checkpoint claiming an approved plan while replay still exposes the
// initial-plan surface.
func (c *Coordinator) commitTaskPlanLifecycle(ctx context.Context, taskID string, planFirst bool, planID string) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return fmt.Errorf("commit task plan lifecycle: task tracker is unavailable")
	}
	if planID != "" && !planFirst {
		return fmt.Errorf("commit task plan lifecycle: plan ID requires plan-first lifecycle")
	}
	item := todoItemByID(c.taskTracker.TodoList().Items(), taskID)
	if item == nil {
		return fmt.Errorf("commit task plan lifecycle: task %s not found", taskID)
	}
	if item.PlanFirst == planFirst && item.PlanID == planID {
		return nil
	}
	return c.CommitTaskTransition(ctx, taskID, item.Status, item.Status, "", "", map[string]interface{}{
		"plan_first": planFirst,
		"plan_id":    planID,
	})
}

type taskTransitionAppendError struct{ cause error }

func (e *taskTransitionAppendError) Error() string {
	return "commit task transition append: " + e.cause.Error()
}
func (e *taskTransitionAppendError) Unwrap() error { return e.cause }

// appendTaskTransition is the controlled durable append primitive for a task
// lifecycle transition. The cancellation event is selected here, at the
// canonical transition owner, so a FailureCancelled TaskError can never be
// represented by a separate side event before the terminal projection commit.
func (c *Coordinator) appendTaskTransition(ctx context.Context, item *TodoItem, metadata map[string]interface{}) (RunEvent, error) {
	if item == nil {
		return RunEvent{}, fmt.Errorf("append task transition: task is nil")
	}
	if item.Status == TaskVerifying && normalizedWorkerVerificationHandoff(item.ResultContract, item.ExecutionReceipt, item.TypedResult) {
		if err := c.sealNormalizedVerificationPublication(ctx, item); err != nil {
			return RunEvent{}, err
		}
	}
	eventType, err := taskTransitionEventType(item)
	if err != nil {
		return RunEvent{}, err
	}
	if eventType == "" {
		return RunEvent{}, fmt.Errorf("append task transition: unsupported task status %s", item.Status)
	}

	payload := c.taskTransitionPayloadWithCoordinator(item)
	for key, value := range metadata {
		payload[key] = value
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return RunEvent{}, fmt.Errorf("commit task transition payload: %w", err)
	}
	key := taskTransitionEventKey(item)
	// A terminal/cancellation transition is itself recovery evidence. Do not
	// let the already-cancelled worker context suppress its durable record.
	appendCtx := context.WithoutCancel(ctx)
	event := RunEvent{Type: eventType, Actor: item.Agent, TaskID: item.ID, IdempotencyKey: key, Payload: rawPayload}
	if grant, ok := metadata["result_repair_grant"].(*ResultRepairGrant); ok && grant.Recovery != nil {
		event.RunID, event.BranchID = grant.RunID, grant.BranchID
	}
	var durable RunEvent
	if grant, ok := metadata["result_repair_grant"].(*ResultRepairGrant); ok && grant.Recovery != nil {
		journal, ok := c.EventJournal().(ConditionalEventJournal)
		if !ok {
			return RunEvent{}, fmt.Errorf("recovery requires conditional event append")
		}
		durable, err = journal.AppendAtHead(ctx, event, grant.Recovery.JournalHeadID)
	} else if item.Status == TaskDone && c.phaseWriter(item) {
		durable, err = c.appendPhaseTerminal(appendCtx, event, item)
	} else if item.MediaBinding != nil && event.Type == string(EventTaskCreated) {
		durable, err = c.appendMediaTaskReset(appendCtx, event)
	} else {
		durable, err = c.EventJournal().Append(appendCtx, event)
	}
	if err != nil {
		return RunEvent{}, &taskTransitionAppendError{cause: err}
	}
	c.eventOnceMu.Lock()
	if c.emittedTaskTransitions == nil {
		c.emittedTaskTransitions = make(map[string]bool)
	}
	c.emittedTaskTransitions[key] = true
	c.emittedTaskTransitions[fmt.Sprintf("%s:%s:%d", item.ID, item.Status, item.Retries)] = true
	c.eventOnceMu.Unlock()
	c.reportHistoricalResult(durable)
	return durable, nil
}

// CommitTaskResetForRetry is the event-first transition boundary for resetting
// a task back to TaskPending for DAG or crash-recovery retries. It appends the
// complete, reset projection payload (with incremented retries and cleared
// output/timing/runtime errors) before mutating TodoList; if the append fails,
// the task status, retry count, and checkpoint remain untouched.
func (c *Coordinator) CommitTaskResetForRetry(ctx context.Context, taskID string, detail string, modelOverride ...string) error {
	return c.commitTaskResetForRetry(ctx, taskID, detail, nil, modelOverride...)
}

// commitTaskResetForRetry includes fresh remediation in the reset projection,
// so a failed append cannot leak an uncommitted correction into the live task.
func (c *Coordinator) commitTaskResetForRetry(ctx context.Context, taskID string, detail string, remediation *RemediationContext, modelOverride ...string) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return fmt.Errorf("commit task reset for retry: task tracker is unavailable")
	}
	c.taskProjectionMu.Lock()
	defer c.taskProjectionMu.Unlock()
	controller := c.occurrenceController(taskID)
	controller.projectionMu.Lock()
	defer controller.projectionMu.Unlock()
	current := todoItemByID(c.taskTracker.TodoList().Items(), taskID)
	if current == nil {
		return fmt.Errorf("commit task reset for retry: task %s not found", taskID)
	}
	if len(modelOverride) > 1 {
		return fmt.Errorf("commit task reset for retry: at most one model override is allowed")
	}
	projected := *current
	if remediation != nil {
		projected.RemediationContext = redactedRemediationContext(remediation)
	}
	// A retry is a new lifecycle occurrence. Clear its active worker lease
	// before the reset becomes visible so a late prior-attempt callback cannot
	// project a result into the admitted retry.
	projected.OccurrenceRevision = current.OccurrenceRevision + 1
	if projected.OccurrenceRevision <= 0 {
		projected.OccurrenceRevision = 1
	}
	projected.DispatchID = ""
	projected.Status = TaskPending
	projected.Detail = detail
	projected.Output = ""
	projected.VerifyResult = nil
	projected.RuntimeError = nil
	projected.FailureEvent = nil
	projected.RecoveryState = RecoveryStateNotStarted
	projected.LastOperation = ""
	projected.Progress = ProgressUnknown
	projected.ProgressCriteria = nil
	projected.StartedAt = time.Time{}
	projected.EndedAt = time.Time{}
	projected.ModelTime = 0
	projected.ToolTime = 0
	projected.TypedResult = nil
	projected.ResultCandidate = nil
	projected.CheckpointPause = false
	projected.Retries = current.Retries + 1
	if len(modelOverride) == 1 && modelOverride[0] != "" {
		projected.Model = modelOverride[0]
	}

	// A retry is a new occurrence. Freeze the exact projected occurrence before
	// its reset event becomes durable; interrupted resume deliberately uses a
	// different path and retains the existing attempt/admission.
	occurrence, err := taskOccurrenceProjectionForRetry(&projected)
	if err != nil {
		return fmt.Errorf("commit task reset for retry projection: %w", err)
	}
	if !c.hasDurableEventJournal() {
		if err := c.taskTracker.TodoList().TryApplyProjectedItem(&projected); err != nil {
			return err
		}
		c.revokeTaskOccurrenceLocked(taskID, controller)
		return nil
	}
	if _, err := c.admitTaskOccurrence(ctx, occurrence, taskID, projected.Retries+1); err != nil {
		return fmt.Errorf("commit task reset for retry admission: %w", err)
	}

	payload := c.taskTransitionPayloadWithCoordinator(&projected)
	payload["reset_for_retry"] = true
	payload["previous_status"] = string(current.Status)

	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("commit task reset for retry payload: %w", err)
	}
	key := taskTransitionEventKey(&projected)
	appendCtx := context.WithoutCancel(ctx)
	resetEvent := RunEvent{
		Type:           string(EventTaskCreated),
		Actor:          projected.Agent,
		TaskID:         projected.ID,
		IdempotencyKey: key,
		Payload:        rawPayload,
	}
	if projected.MediaBinding != nil {
		_, err = c.appendMediaTaskReset(appendCtx, resetEvent)
	} else {
		_, err = c.EventJournal().Append(appendCtx, resetEvent)
	}
	if err != nil {
		return fmt.Errorf("commit task reset for retry append: %w", err)
	}
	c.eventOnceMu.Lock()
	if c.emittedTaskTransitions == nil {
		c.emittedTaskTransitions = make(map[string]bool)
	}
	c.emittedTaskTransitions[key] = true
	c.emittedTaskTransitions[taskTransitionEventKey(&projected)] = true
	c.emittedTaskTransitions[fmt.Sprintf("%s:%s:%d", projected.ID, projected.Status, projected.Retries)] = true
	c.eventOnceMu.Unlock()

	if err := c.taskTracker.TodoList().TryApplyProjectedItem(&projected); err != nil {
		return fmt.Errorf("apply task reset for retry after durable append: %w", err)
	}
	c.revokeTaskOccurrenceLocked(taskID, controller)
	return nil
}

// CommitStaleGateVerifierReset creates a new pending occurrence for a
// terminal gate verifier whose attestation belongs to an earlier invocation.
// Unlike a recovery retry, this refresh does not consume retry budget or
// discard historical context manifests.
func (c *Coordinator) CommitStaleGateVerifierReset(ctx context.Context, taskID string) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return fmt.Errorf("commit stale gate verifier reset: task tracker is unavailable")
	}
	c.taskProjectionMu.Lock()
	defer c.taskProjectionMu.Unlock()
	controller := c.occurrenceController(taskID)
	controller.projectionMu.Lock()
	defer controller.projectionMu.Unlock()
	current := todoItemByID(c.taskTracker.TodoList().Items(), taskID)
	if current == nil {
		return fmt.Errorf("commit stale gate verifier reset: task %s not found", taskID)
	}
	projected := *current
	projected.OccurrenceRevision = current.OccurrenceRevision + 1
	if projected.OccurrenceRevision <= 0 {
		projected.OccurrenceRevision = 1
	}
	projected.DispatchID = ""
	projected.Status = TaskPending
	projected.Detail = "stale_gate_verification"
	projected.Output = ""
	projected.VerifyResult = nil
	projected.RuntimeError = nil
	projected.ExecutionReceipt = nil
	projected.FailureEvent = nil
	projected.Resolution = nil
	projected.RecoveryState = RecoveryStateNotStarted
	projected.LastOperation = ""
	projected.Progress = ProgressUnknown
	projected.ProgressCriteria = nil
	projected.StartedAt = time.Time{}
	projected.EndedAt = time.Time{}
	projected.ModelTime = 0
	projected.ToolTime = 0
	projected.TypedResult = nil
	projected.ResultCandidate = nil
	projected.CheckpointPause = false

	if !c.hasDurableEventJournal() {
		if err := c.taskTracker.TodoList().TryApplyProjectedItem(&projected); err != nil {
			return err
		}
		c.revokeTaskOccurrenceLocked(taskID, controller)
		return nil
	}
	payload := c.taskTransitionPayloadWithCoordinator(&projected)
	payload["reset_reason"] = "stale_gate_verification"
	payload["previous_status"] = string(current.Status)
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("commit stale gate verifier reset payload: %w", err)
	}
	key := fmt.Sprintf("stale-gate-reset:%s:%s:%d", c.executionRunID, projected.ID, projected.OccurrenceRevision)
	if _, err := c.EventJournal().Append(context.WithoutCancel(ctx), RunEvent{
		Type: string(EventTaskCreated), Actor: projected.Agent, TaskID: projected.ID,
		IdempotencyKey: key, Payload: rawPayload,
	}); err != nil {
		return fmt.Errorf("commit stale gate verifier reset append: %w", err)
	}
	if err := c.taskTracker.TodoList().TryApplyProjectedItem(&projected); err != nil {
		return fmt.Errorf("apply stale gate verifier reset after durable append: %w", err)
	}
	c.revokeTaskOccurrenceLocked(taskID, controller)
	return nil
}

// CommitTaskCreation is the event-first creation boundary for new tasks. It
// reserves IDs and delegates to CommitTaskCreationResolved, which appends
// complete task_created payloads and makes each successfully appended task
// visible in the projection before continuing. A crash after append and before
// checkpoint is recoverable by replay; an append failure returns the partial
// result (the tasks whose events are already durable and visible) together
// with the error, so no durable event is ever left without a projection entry.
func (c *Coordinator) CommitTaskCreation(ctx context.Context, specs []TodoSpec) ([]*TodoItem, error) {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return nil, fmt.Errorf("commit task creation: task tracker is unavailable")
	}
	if len(specs) == 0 {
		return nil, nil
	}
	ids := c.taskTracker.TodoList().ReserveIDs(len(specs))
	return c.CommitTaskCreationResolved(ctx, specs, ids)
}

// CommitTaskCreationResolved is the event-first creation boundary for a batch
// whose IDs were already reserved by the caller. Reserving IDs first lets the
// caller resolve index-based DAG/recovery edges (DependsOn, OnFailure) to real
// todo IDs before the durable task_created payload is serialized, so the
// initial event carries the complete execution contract (PR-05).
//
// Each item is appended to the journal and then immediately added to TodoList
// (firing the checkpoint callback). A failure on the Nth append therefore
// leaves the first N-1 tasks durable AND visible: the returned slice is the
// explicit partial result and the error reports the failed append. Callers
// that cannot proceed with a partial batch must treat the returned items as
// already-committed work, never as orphans to be recreated.
func (c *Coordinator) CommitTaskCreationResolved(ctx context.Context, specs []TodoSpec, ids []string) ([]*TodoItem, error) {
	return c.commitTaskCreationResolved(ctx, specs, ids, false)
}

func (c *Coordinator) commitTaskCreationResolved(ctx context.Context, specs []TodoSpec, ids []string, atomic bool) ([]*TodoItem, error) {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return nil, fmt.Errorf("commit task creation: task tracker is unavailable")
	}
	if len(specs) == 0 {
		return nil, nil
	}
	if len(ids) != len(specs) {
		return nil, fmt.Errorf("commit task creation: reserved %d IDs for %d specs", len(ids), len(specs))
	}
	tl := c.taskTracker.TodoList()
	items := make([]*TodoItem, len(specs))
	for i, spec := range specs {
		items[i] = todoItemFromSpec(spec, ids[i])
		if err := c.validateTaskMediaCreation(ctx, items[i]); err != nil {
			return nil, err
		}
	}
	if !c.hasDurableEventJournal() {
		for _, item := range items {
			if err := c.validateTaskHistoricalResultBinding(context.WithoutCancel(ctx), item); err != nil {
				return nil, err
			}
		}
		tl.AddReserved(items)
		c.markAdmittedTodoIDs(items)
		return items, nil
	}

	appendCtx := context.WithoutCancel(ctx)
	if atomic {
		if err := c.appendTaskCreationBatch(appendCtx, items); err != nil {
			return nil, fmt.Errorf("commit task creation batch: %w", err)
		}
		c.projectCreatedTasks(items)
		return items, nil
	}

	var created []*TodoItem
	for _, item := range items {
		event, err := c.taskCreationEvent(appendCtx, item)
		if err != nil {
			return created, err
		}
		if err := c.appendMediaTaskCreation(appendCtx, event, item); err != nil {
			return created, fmt.Errorf("commit task creation append: %w", err)
		}
		created = append(created, item)
		c.projectCreatedTasks([]*TodoItem{item})
	}
	return created, nil
}

func (c *Coordinator) taskCreationEvent(ctx context.Context, item *TodoItem) (RunEvent, error) {
	if err := c.validateTaskCreationAdmission(ctx, item); err != nil {
		return RunEvent{}, err
	}
	payload, err := json.Marshal(c.taskTransitionPayloadWithCoordinator(item))
	if err != nil {
		return RunEvent{}, fmt.Errorf("commit task creation payload: %w", err)
	}
	return RunEvent{
		Type: string(EventTaskCreated), Actor: item.Agent, TaskID: item.ID,
		IdempotencyKey: taskTransitionEventKey(item), Payload: payload,
	}, nil
}

func (c *Coordinator) projectCreatedTasks(items []*TodoItem) {
	c.eventOnceMu.Lock()
	if c.emittedTaskTransitions == nil {
		c.emittedTaskTransitions = make(map[string]bool)
	}
	for _, item := range items {
		c.emittedTaskTransitions[taskTransitionEventKey(item)] = true
		c.emittedTaskTransitions[fmt.Sprintf("%s:%s:%d", item.ID, item.Status, item.Retries)] = true
	}
	c.eventOnceMu.Unlock()
	c.markAdmittedTodoIDs(items)
	c.taskTracker.TodoList().AddReserved(items)
}

// CommitTaskRemoval is the event-first boundary for removing tasks from the
// projection (for example suppressed duplicate delegation). It appends a
// task_removed event per live task before DeleteIDs mutates TodoList, so a
// crash between append and checkpoint cannot resurrect a suppressed task on
// replay.
func (c *Coordinator) CommitTaskRemoval(ctx context.Context, taskIDs ...string) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return fmt.Errorf("commit task removal: task tracker is unavailable")
	}
	if len(taskIDs) == 0 {
		return nil
	}
	if !c.hasDurableEventJournal() {
		c.taskTracker.TodoList().DeleteIDs(taskIDs...)
		return nil
	}

	appendCtx := context.WithoutCancel(ctx)
	var appended []string
	for _, id := range taskIDs {
		item := todoItemByID(c.taskTracker.TodoList().Items(), id)
		if item == nil {
			continue
		}
		event, err := taskRemovalEvent(item)
		if err != nil {
			return err
		}
		if _, err := c.EventJournal().Append(appendCtx, event); err != nil {
			// Keep the projection aligned with the durable events: remove the
			// items whose removal was already appended before surfacing the
			// error, so replay and checkpoint cannot disagree.
			if len(appended) > 0 {
				c.taskTracker.TodoList().DeleteIDs(appended...)
			}
			return fmt.Errorf("commit task removal append: %w", err)
		}
		appended = append(appended, id)
	}
	c.taskTracker.TodoList().DeleteIDs(taskIDs...)
	return nil
}

func (c *Coordinator) commitTaskRemovalBatch(ctx context.Context, items []*TodoItem, ids []string) error {
	if c.hasDurableEventJournal() {
		events := make([]RunEvent, 0, len(items))
		for _, item := range items {
			event, err := taskRemovalEvent(item)
			if err != nil {
				return err
			}
			events = append(events, event)
		}
		if err := c.appendAtomicTaskEvents(ctx, events, nil); err != nil {
			return err
		}
	}
	c.taskTracker.TodoList().DeleteIDs(ids...)
	return nil
}

func taskRemovalEvent(item *TodoItem) (RunEvent, error) {
	payload, err := json.Marshal(map[string]string{
		"id": item.ID, "status": string(item.Status), "desc": item.Desc, "agent": item.Agent,
	})
	if err != nil {
		return RunEvent{}, fmt.Errorf("commit task removal payload: %w", err)
	}
	return RunEvent{
		Type: string(EventTaskRemoved), Actor: item.Agent, TaskID: item.ID,
		IdempotencyKey: "removed:" + taskTransitionEventKey(item), Payload: payload,
	}, nil
}

// CommitTaskResolution is the event-first boundary for reconcile_task. It
// appends a task_resolution event carrying the full projected payload before
// SetTaskResolution mutates TodoList, so the resolution and its evidence
// survive restart and branch replay. The tool request is rejected when the
// append fails.
func (c *Coordinator) CommitTaskResolution(ctx context.Context, taskID string, resolution *TaskResolution) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return fmt.Errorf("commit task resolution: task tracker is unavailable")
	}
	current := todoItemByID(c.taskTracker.TodoList().Items(), taskID)
	if current == nil {
		return fmt.Errorf("commit task resolution: %w", &unknownTaskError{taskID: taskID})
	}
	// Validate before appending so an invalid resolution never becomes durable
	// while the projection rejects it.
	if resolution != nil {
		if err := ValidateResolution(resolution, taskID, c.taskTracker.TodoList().Items(), c.taskTracker.TodoList().RunID()); err != nil {
			return err
		}
		if resolution.Status == "superseded" || resolution.Status == "reconciled" {
			resolver := c.todoItemByID(resolution.ResolvedBy)
			if resolver.ResultContract != nil {
				if err := c.validateAcceptedDependencyPayloadWithContext(ctx, resolver); err != nil {
					return fmt.Errorf("resolution payload: %w", err)
				}
			}
			attempt := c.taskAttempt(resolver.ID)
			if resolver.TypedResult != nil && resolver.TypedResult.Attempt > 0 {
				attempt = resolver.TypedResult.Attempt
			}
			if err := c.validateRequiredEvidenceDelivery(ctx, resolver.ID, attempt); err != nil {
				return err
			}
		}
	}
	if !c.hasDurableEventJournal() {
		if err := c.taskTracker.TodoList().SetTaskResolution(taskID, resolution); err != nil {
			return err
		}
		c.recoverWorkflowAfterResolution(taskID)
		return nil
	}

	projected := *current
	projected.Resolution = resolution
	payload := c.taskTransitionPayloadWithCoordinator(&projected)
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("commit task resolution payload: %w", err)
	}
	key := "resolution:" + taskTransitionEventKey(current)
	appendCtx := context.WithoutCancel(ctx)
	if _, err := c.EventJournal().Append(appendCtx, RunEvent{
		Type:           string(EventTaskResolution),
		Actor:          current.Agent,
		TaskID:         current.ID,
		IdempotencyKey: key,
		Payload:        rawPayload,
	}); err != nil {
		return fmt.Errorf("commit task resolution append: %w", err)
	}
	if err := c.taskTracker.TodoList().SetTaskResolution(taskID, resolution); err != nil {
		return err
	}
	c.recoverWorkflowAfterResolution(taskID)
	return nil
}

// recoverWorkflowAfterResolution un-wedges the runtime workflow when the task
// just resolved via reconcile_task is exactly the one whose terminal failure
// previously drove the workflow into PhaseFailed. reconcile_task's own tool
// description promises resolution "remov[es] it from the unresolved failed
// tasks finish gate" — that held for the TodoItem-level acceptance/finish
// checks (which already treat superseded/reconciled/waived items as
// resolved) but not for phaseWorkflow's own FAILED phase, which has no other
// exit: PhaseFailed has no entry in allowedTransitions, so without this call
// a validly-reconciled run stayed permanently wedged, with finish and
// reconcile_task both structurally unable to make further progress.
func (c *Coordinator) recoverWorkflowAfterResolution(taskID string) {
	if c == nil || c.phaseWorkflow == nil {
		return
	}
	if !c.phaseWorkflow.reconcileFailure(taskID) {
		return
	}
	if c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return
	}
	_ = c.phaseWorkflow.observe(c.taskTracker.TodoList().Items())
}

func (c *Coordinator) hasDurableEventJournal() bool {
	if c == nil {
		return false
	}
	if c.eventStore != nil {
		return true
	}
	switch journal := c.eventJournal.(type) {
	case nil:
		return false
	case eventStoreJournal:
		return journal.store != nil
	case *eventStoreJournal:
		return journal != nil && journal.store != nil
	default:
		return true
	}
}

func (c *Coordinator) commitTaskTransitionFromCurrent(ctx context.Context, taskID string, next TaskStatus, detail, output string, metadata map[string]interface{}) error {
	return c.commitTaskTransition(ctx, taskID, nil, 0, next, detail, output, metadata)
}

func todoItemByID(items []*TodoItem, id string) *TodoItem {
	for _, item := range items {
		if item != nil && item.ID == id {
			return item
		}
	}
	return nil
}

func eventTypeForTaskStatus(status TaskStatus) string {
	switch status {
	case TaskPending:
		return string(EventTaskCreated)
	case TaskPlanned:
		return string(EventTaskPlanned)
	case TaskInProgress:
		return string(EventTaskStarted)
	case TaskVerifying:
		return string(EventTaskVerifying)
	case TaskPaused:
		return string(EventTaskPaused)
	case TaskDone:
		return string(EventTaskCompleted)
	case TaskError:
		return string(EventTaskFailed)
	case TaskSkipped:
		return string(EventTaskSkipped)
	case TaskBlocked:
		return string(EventTaskBlocked)
	case TaskProtocolIncomplete:
		return string(EventTaskProtocolIncomplete)
	default:
		return ""
	}
}

func taskTransitionEventType(item *TodoItem) (string, error) {
	if item == nil {
		return "", fmt.Errorf("task transition event type: task is nil")
	}
	eventType := eventTypeForTaskStatus(item.Status)
	if item.Status == TaskError && item.FailureEvent != nil && item.FailureEvent.FailureClass == FailureCancelled {
		eventType = string(EventTaskCancelled)
	}
	if eventType == string(EventTaskCancelled) && (item.Status != TaskError || item.FailureEvent == nil || item.FailureEvent.FailureClass != FailureCancelled) {
		return "", fmt.Errorf("task transition event type: task_cancelled requires TaskError and FailureCancelled")
	}
	return eventType, nil
}

func taskTransitionPayload(item *TodoItem) map[string]interface{} {
	return taskTransitionPayloadWithCoordinator(item, nil)
}

func (c *Coordinator) taskTransitionPayloadWithCoordinator(item *TodoItem) map[string]interface{} {
	return taskTransitionPayloadWithCoordinator(item, c)
}

func taskTransitionPayloadWithCoordinator(item *TodoItem, c *Coordinator) map[string]interface{} {
	if item == nil {
		return nil
	}
	payload := map[string]interface{}{
		"id":                               item.ID,
		"phase":                            item.Phase,
		"action":                           item.Action,
		"action_progress":                  cloneActionProgress(item.ActionProgress),
		"plan_task_id":                     item.PlanTaskID,
		"plan_first":                       item.PlanFirst,
		"plan_id":                          item.PlanID,
		"contract_id":                      item.ContractID,
		"contract_hash":                    item.ContractHash,
		"contract_revision":                item.ContractRevision,
		"status":                           string(item.Status),
		"detail":                           item.Detail,
		"checkpoint_pause":                 item.CheckpointPause,
		"occurrence_revision":              item.OccurrenceRevision,
		"dispatch_id":                      item.DispatchID,
		"max_retries":                      item.MaxRetries,
		"retries":                          item.Retries,
		"agent":                            item.Agent,
		"goal":                             item.Goal,
		"sidecar":                          item.Sidecar,
		"summarize":                        item.Summarize,
		"output_mode":                      item.OutputMode,
		"context_files":                    item.ContextFiles,
		"requires":                         item.Requires,
		"constraints":                      item.Constraints,
		"skills":                           item.Skills,
		"injected_skills":                  item.InjectedSkills,
		"loaded_skills":                    item.LoadedSkills,
		"source":                           item.Source,
		"parent_id":                        item.ParentID,
		"depends_on":                       item.DependsOn,
		"order_after":                      item.OrderAfter,
		"on_failure":                       item.OnFailure,
		"on_failure_classes":               item.OnFailureClasses,
		"escalate":                         item.Escalate,
		"adversarial_verify":               item.AdversarialVerify,
		"kind":                             item.Kind,
		"advances":                         item.Advances,
		"expected_state_change":            item.ExpectedStateChange,
		"progress":                         item.Progress,
		"progress_criteria":                item.ProgressCriteria,
		"failure_fingerprints":             item.FailureFingerprints,
		"execution":                        item.Execution,
		"optional":                         item.Optional,
		"resource_claims":                  item.ResourceClaims,
		"resources":                        item.Resources,
		"recovery_hypothesis":              item.RecoveryHypothesis,
		"side_effect":                      item.SideEffect,
		"recovery":                         item.Recovery,
		"reconcile_tool":                   item.ReconcileTool,
		"recovery_state":                   item.RecoveryState,
		"runtime_error":                    item.RuntimeError,
		"resolution":                       item.Resolution,
		"diagnostic_hints":                 item.DiagnosticHints,
		"last_operation":                   item.LastOperation,
		"decision_profile":                 item.DecisionProfile,
		"decision_options":                 item.DecisionOptions,
		"decision_assumptions":             item.DecisionAssumptions,
		"decision_facts":                   item.DecisionFacts,
		"decision_artifacts":               item.DecisionArtifacts,
		"decision_base_rates":              item.DecisionBaseRates,
		"decision_provenance":              item.DecisionProvenance,
		"action_input_bindings":            item.ActionInputBindings,
		"run_input_snapshot_id":            item.RunInputSnapshotID,
		"run_input_snapshot_hash":          item.RunInputSnapshotHash,
		"materialized_action_payload_hash": item.MaterializedActionPayloadHash,
		"bound_inputs":                     item.BoundInputs,
		"attempt":                          item.Retries + 1,
	}
	if c != nil && c.session != nil {
		payload["team"] = c.session.Config.Name
	}
	// A typed target is the sole durable execution identity for new
	// occurrences. The legacy model/topology fields remain accepted below only
	// for target-less historical projections.
	if item.ExecutionTarget.IsZero() {
		payload["model"] = item.Model
		payload["model_topology"] = cloneModelTopology(item.ModelTopology)
	}
	// Canonical task occurrences persist ExecutionTarget/BackendBinding. Keep
	// the old provider marker only when serializing a legacy, target-less
	// projection so historical fixtures remain readable; newly admitted task
	// transitions never dual-write the retired identity field.
	if item.ExecutionTarget.IsZero() && strings.TrimSpace(item.SubagentProvider) != "" {
		payload["subagent_provider"] = item.SubagentProvider
	}
	if item.ExecutionTarget.IsZero() && item.ProviderBinding != nil {
		payload["provider_binding"] = item.ProviderBinding
	}
	if item.BackendBinding != nil {
		payload["backend_binding"] = item.BackendBinding
	}
	if !item.ExecutionTarget.IsZero() {
		payload["execution_target"] = item.ExecutionTarget
	}
	if len(item.ExecutionTopology) > 0 {
		payload["execution_topology"] = cloneExecutionTopology(item.ExecutionTopology)
	}
	if item.RemediationContext != nil {
		payload["remediation_context"] = item.RemediationContext
	}
	addTaskMediaPayload(payload, item)
	failureTransition := item.Status == TaskError || item.Status == TaskBlocked || item.Status == TaskProtocolIncomplete
	if !failureTransition {
		payload["desc"] = item.Desc
		payload["summary"] = item.Detail
		payload["output"] = item.Output
	} else {
		failureClass := classifyTaskFailure(errors.New(item.Detail))
		disposition := RetryNone
		if item.Status == TaskProtocolIncomplete {
			failureClass = FailureProtocol
			disposition = ReconcileOnly
		}
		var failure *FailureEventPayload
		if item.FailureEvent != nil {
			failure = cloneFailureEventPayload(item.FailureEvent)
		} else if c != nil {
			failure = c.failureEventForItem(item, failureClass, disposition, item.Detail, FailureFingerprint{}, item.ID)
		} else {
			var coord *Coordinator
			failure = coord.failureEventForItem(item, failureClass, disposition, item.Detail, FailureFingerprint{}, item.ID)
		}
		for key, value := range failureEventPayloadMap(failure) {
			payload[key] = value
		}
		payload["summary"] = failureSummary(item)
		// Canonical lifecycle data must round-trip the checkpoint. Display
		// summaries are bounded separately; truncating here loses durable work.
		payload["output"] = utils.RedactSecrets(item.Output)
		payload["output_complete"] = true
	}
	projectTaskActiveFailure(payload, item, failureTransition)
	if item.Verify != "" {
		payload["verify"] = item.Verify
		payload["verify_mode"] = item.VerifyMode
	}
	addTaskEvidenceBindingPayload(payload, item)
	if item.VerifySpec != nil {
		payload["verify_spec"] = item.VerifySpec
	}
	if item.WorksetBinding != nil {
		payload["workset_binding"] = item.WorksetBinding
	}
	if item.WorksetReceipt != nil {
		payload["workset_receipt"] = item.WorksetReceipt
	}
	if item.DynamicToolAuthorization != nil {
		payload["dynamic_tool_authorization"] = cloneDynamicToolAuthorizationSnapshot(item.DynamicToolAuthorization)
	}
	if item.ResourceScopeSnapshot != nil {
		payload["resource_scope_snapshot"] = cloneTaskResourceScopeSnapshot(item.ResourceScopeSnapshot)
	}
	if item.ResultContract != nil {
		payload["result_contract"] = item.ResultContract.clone()
	}
	if item.DependencyResultView != nil {
		payload["dependency_result_view"] = item.DependencyResultView.clone()
	}
	if item.HistoricalResultBinding != nil {
		payload["historical_result_binding"] = item.HistoricalResultBinding.clone()
	}
	if item.WorkerWorkspace != nil {
		payload["worker_workspace"] = item.WorkerWorkspace.clone()
	}
	if item.WorkItem != nil {
		payload["work_item"] = item.WorkItem.clone()
	}
	if item.ExecutionRoute != nil {
		payload["execution_route"] = item.ExecutionRoute.clone()
	}
	if item.CatalogAction != nil {
		payload["catalog_action"] = item.CatalogAction.clone()
	}
	if item.VerifyResult != nil {
		payload["verify_result"] = item.VerifyResult
	}
	if item.ResultCandidate != nil {
		payload["result_candidate"] = item.ResultCandidate
	}
	if item.TypedResult != nil {
		payload["typed_result"] = item.TypedResult
	}
	if item.ExecutionReceipt != nil {
		payload["execution_receipt"] = item.ExecutionReceipt
	}
	if len(item.ExecutionReceipts) > 0 {
		payload["execution_receipts"] = item.ExecutionReceipts
	}
	if len(item.MemoryManifests) > 0 {
		payload["memory_manifests"] = item.MemoryManifests
	}
	if len(item.ContextManifests) > 0 {
		payload["context_manifests"] = item.ContextManifests
	}
	return payload
}

func addTaskEvidenceBindingPayload(payload map[string]interface{}, item *TodoItem) {
	// Write the bindings only when used to preserve historical task payloads.
	if item.EvidenceInventoryBinding != nil {
		payload["evidence_inventory_binding"] = item.EvidenceInventoryBinding
	}
	if item.VerifiedBoundProgressAt != "" {
		payload["verified_bound_progress_at"] = item.VerifiedBoundProgressAt
	}
	if len(item.EvidenceFrom) > 0 {
		payload["evidence_from"] = append([]string(nil), item.EvidenceFrom...)
	}
}

func isMemoryOutcomeTerminalEvent(eventType string) bool {
	switch eventType {
	case "task_completed", "task_failed", "task_blocked", "task_protocol_incomplete":
		return true
	default:
		return false
	}
}

// taskTransitionEventKey identifies the exact canonical task shadow already
// emitted. Keeping only ID/status/retry suppresses receipts, typed results,
// and other same-status projection updates; a later checkpoint would then be
// ahead of replay after a crash. The digest makes every replay-relevant task
// mutation a new durable projection event while preserving idempotency for an
// unchanged shadow.
func taskTransitionEventKey(item *TodoItem) string {
	if item == nil {
		return ""
	}
	base := fmt.Sprintf("%s:%s:%d", item.ID, item.Status, item.Retries)
	// An unchanged status/body can begin a new attempt. Keep legacy keys for
	// lease-less projections, but never deduplicate a new occurrence lease.
	if item.OccurrenceRevision > 0 || item.DispatchID != "" {
		base += fmt.Sprintf(":lease-%d:%s", item.OccurrenceRevision, item.DispatchID)
	}
	shadow := toCanonicalTaskShadow(item)
	// Observations have their own canonical action_progress event. A heartbeat
	// must not synthesize another task lifecycle transition at checkpoint time.
	shadow.ActionProgress = nil
	data, err := json.Marshal(shadow)
	if err != nil {
		// The payload marshal on the durable path will fail closed immediately
		// afterwards. Keep this deterministic fallback only so the caller can
		// surface that original marshal error.
		return base + ":canonical-unserializable"
	}
	redacted, err := redactJSONPreservingRuntimeOutputs(data)
	if err != nil {
		return base + ":canonical-unserializable"
	}
	sum := sha256.Sum256(redacted)
	return base + ":canonical-" + hex.EncodeToString(sum[:16])
}

// emitArtifactEvents dual-writes one artifact_created event per artifact path
// declared by a completed task's typed result. Emission is idempotent per
// (task, path) within this coordinator instance.
func (c *Coordinator) emitArtifactEvents(item *TodoItem) {
	if c.eventStore == nil || item == nil || item.TypedResult == nil {
		return
	}
	for _, art := range item.TypedResult.Artifacts {
		if art.Path == "" {
			continue
		}
		key := fmt.Sprintf("artifact:%s:%s", item.ID, art.Path)
		c.eventOnceMu.Lock()
		alreadyEmitted := c.emittedTaskTransitions[key]
		c.eventOnceMu.Unlock()
		if alreadyEmitted {
			continue
		}

		payload, _ := json.Marshal(map[string]interface{}{
			"artifact":    art,
			"path":        art.Path,
			"description": art.Description,
			"task_id":     item.ID,
		})
		if _, err := c.emitEventOnce(key, RunEvent{
			Type:    "artifact_created",
			Actor:   item.Agent,
			TaskID:  item.ID,
			Payload: payload,
		}); err != nil {
			log.Printf("warning: dual-write artifact event emit failed for %s (%s): %v", item.ID, art.Path, err)
			continue
		}
	}
}

// EventStore returns the active EventStore for the coordinator (may be nil).
func (c *Coordinator) EventStore() *EventStore {
	if c == nil {
		return nil
	}
	return c.eventStore
}

// DualWriteFailures returns the count of canonical event appends that failed
// or left a learning gap. The name predates the retirement of the legacy
// execution-event log that once shared the count.
func (c *Coordinator) DualWriteFailures() int64 {
	if c == nil {
		return 0
	}
	return c.dualWriteFailures.Load()
}
