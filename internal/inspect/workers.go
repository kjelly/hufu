package inspect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/auditverify"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/team"
)

// Worker attempt activities, derived only from lifecycle state.
const (
	WorkerActivityQueued           = "queued"
	WorkerActivityFallback         = "fallback"
	WorkerActivityIntegrating      = "integrating"
	WorkerActivityResultRepair     = "result_repair"
	WorkerActivityResultCollection = "result_collection"
	WorkerActivityVerifying        = "verifying"
	WorkerActivityRunning          = "running"
	WorkerActivityTerminal         = "terminal"
	WorkerActivityUnknown          = "unknown"
)

// WorkerAttemptView is one worker attempt as recorded by canonical runtime
// state. It carries identities, enums, targets, and counters only: never
// output, prompts, tool arguments or results, or transcript content.
type WorkerAttemptView struct {
	ToolLoop          *team.ToolLoopEvidence `json:"tool_loop,omitempty"`
	WorkStopReason    string                 `json:"work_stop_reason,omitempty"`
	AttemptKey        string                 `json:"attempt_key"`
	RunID             string                 `json:"run_id"`
	InvocationRunID   string                 `json:"invocation_run_id,omitempty"`
	TaskID            string                 `json:"task_id"`
	Agent             string                 `json:"agent"`
	StartedEventID    string                 `json:"started_event_id"`
	Attempt           int                    `json:"attempt"`
	OccurrenceAttempt int                    `json:"occurrence_attempt"`

	TaskStatus string `json:"task_status"`
	Activity   string `json:"activity"`

	ExecutionTarget string `json:"execution_target,omitempty"`
	CandidateIndex  *int   `json:"candidate_index,omitempty"`
	RouteName       string `json:"route_name,omitempty"`

	WorkspaceMode     string `json:"workspace_mode"`
	AttemptWorldID    string `json:"attempt_world_id,omitempty"`
	AttemptWorldState string `json:"attempt_world_state,omitempty"`

	StartedAt      time.Time `json:"started_at,omitzero"`
	FinishedAt     time.Time `json:"finished_at,omitzero"`
	DurationMillis int64     `json:"duration_ms,omitempty"`

	// Usage is nil when unknown (a running attempt has no receipt yet).
	Usage *team.ExecutionUsage `json:"usage,omitempty"`

	ResultContractID             string `json:"result_contract_id,omitempty"`
	ResultValidation             string `json:"result_validation,omitempty"`
	ResultCollectionState        string `json:"result_collection_state,omitempty"`
	ResultCollectionTurns        int    `json:"result_collection_turns,omitempty"`
	ResultCollectionLimit        int    `json:"result_collection_limit,omitempty"`
	ResultCollectionFailure      string `json:"result_collection_failure,omitempty"`
	ResultRecovery               string `json:"result_recovery,omitempty"`
	ResultRecoveryOriginalReason string `json:"result_recovery_original_reason,omitempty"`
	ResultRecoveryFingerprint    string `json:"result_recovery_fingerprint,omitempty"`

	FailureClass  string `json:"failure_class,omitempty"`
	RetryCount    int    `json:"retry_count"`
	FallbackCount int    `json:"fallback_count"`
}

// attemptBuilder accumulates one attempt's events between its start and the
// next attempt of the same task.
type attemptBuilder struct {
	view          WorkerAttemptView
	ordinal       int64
	lastEventType string
	lastStatus    team.TaskStatus
	// The fields below serve the run and task projections. They come only
	// from the attempt's own dispatch: closed is set once the task is reset or
	// moves to a later occurrence, after which the hub fields above still
	// absorb events (a skip after a retry reset) that these ignore.
	ownStatus       team.TaskStatus
	ownFailureClass string
	ownTarget       string
	started         bool
	closed          bool
	// Receipts by attemptReceiptKey. priorReceipts holds the version of each
	// receipt the task already had when the attempt started and seenReceipts
	// the latest version in its events so far. ownReceipts are the ones the
	// attempt recorded: new, or a version that replaced a prior one.
	priorReceipts map[string]string
	seenReceipts  map[string]string
	ownReceipts   map[string]bool
	worldState    string
	finished      time.Time
	eventReceipt  *team.ExecutionReceipt
	fallbackTo    *execution.ExecutionTarget
	fallbackIndex *int
}

type pendingFallback struct {
	fromAttempt int
	to          *execution.ExecutionTarget
	index       *int
}

type lifecyclePayload struct {
	Status           team.TaskStatus        `json:"status"`
	Agent            string                 `json:"agent"`
	Attempt          int                    `json:"attempt"`
	DispatchAttempt  *int                   `json:"dispatch_attempt"`
	ExecutionReceipt *team.ExecutionReceipt `json:"execution_receipt"`
	// ExecutionTarget is the target the task is bound to as of the event.
	ExecutionTarget execution.ExecutionTarget `json:"execution_target"`
	// ExecutionReceipts is the task's receipt list as of the event.
	ExecutionReceipts []team.ExecutionReceipt `json:"execution_receipts"`
	FailureEvent      *struct {
		FailureClass team.TaskFailureClass `json:"failure_class"`
	} `json:"failure_event"`
}

type attemptWorldPayload struct {
	WorldID string `json:"world_id"`
}

type fallbackPayload struct {
	FromAttempt    int                        `json:"from_attempt"`
	ToTarget       *execution.ExecutionTarget `json:"to_target"`
	CandidateIndex *int                       `json:"candidate_index"`
}

var attemptWorldEventStates = map[string]string{
	string(team.EventAttemptWorkspacePrepared):        "prepared",
	string(team.EventAttemptWorkspaceApplyStarted):    "applying",
	string(team.EventAttemptWorkspaceApplied):         "applied",
	string(team.EventAttemptWorkspaceApplyConflicted): "conflicted",
	string(team.EventAttemptWorkspaceDiscarded):       "discarded",
	string(team.EventAttemptWorkspaceOrphanRemoved):   "removed",
}

var taskLifecycleEvents = map[string]bool{
	string(team.EventTaskStarted): true, string(team.EventTaskVerifying): true, string(team.EventTaskPaused): true,
	string(team.EventTaskCompleted): true, string(team.EventTaskFailed): true, string(team.EventTaskBlocked): true,
	string(team.EventTaskSkipped): true, string(team.EventTaskProtocolIncomplete): true, string(team.EventTaskCancelled): true,
	string(team.EventTaskPlanned): true,
}

// ProjectWorkerAttempts rebuilds every worker attempt from the canonical
// events and the current todos. It is pure: it never writes a store or the
// session, and now is injected, so equal inputs give equal output.
//
// An attempt starts at a task_started event carrying dispatch_attempt; other
// task_started events (re-commits of an in-progress task) belong to the
// attempt already open. Its key derives from that event's durable ID.
func ProjectWorkerAttempts(todos []*team.TodoItem, events []IndexedEvent, now time.Time) []WorkerAttemptView {
	views, _ := projectWorkerAttemptsContext(context.Background(), todos, events, now)
	return views
}

func projectWorkerAttemptsContext(ctx context.Context, todos []*team.TodoItem, events []IndexedEvent, now time.Time) ([]WorkerAttemptView, error) {
	attempts, err := projectLifecycleAttempts(ctx, todos, events, now)
	if err != nil {
		return nil, err
	}
	views := make([]WorkerAttemptView, len(attempts))
	for i, attempt := range attempts {
		views[i] = attempt.view
	}
	return views, nil
}

// lifecycleAttempt pairs an attempt's view with what its own dispatch
// recorded: the last status and failure class before the task was reset or
// moved to a later occurrence (closed), and which receipts the task already
// had when it started or gained while it ran. The view instead reports the
// task's current status for the latest attempt.
type lifecycleAttempt struct {
	view            WorkerAttemptView
	lifecycleStatus team.TaskStatus
	failureClass    string
	closed          bool
	// target is the execution target the dispatch itself recorded. The view's
	// target can come from a receipt of an earlier dispatch that used the
	// same dispatch number.
	target string
	// priorReceipts maps each receipt the task already had when the attempt
	// started to its version, and ownReceipts marks those the attempt itself
	// recorded; see attemptBuilder.
	priorReceipts map[string]string
	ownReceipts   map[string]bool
}

func projectLifecycleAttempts(ctx context.Context, todos []*team.TodoItem, events []IndexedEvent, now time.Time) ([]lifecycleAttempt, error) {
	byTask := make(map[string]*team.TodoItem, len(todos))
	for _, item := range todos {
		if item != nil {
			byTask[item.ID] = item
		}
	}
	ordered := append([]IndexedEvent(nil), events...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Ordinal < ordered[j].Ordinal })

	seen := make(map[string]bool)
	createdRun := make(map[string]string)
	current := make(map[string]*attemptBuilder)
	dispatchFallbacks := make(map[string]int)
	pending := make(map[string]pendingFallback)
	var attempts []*attemptBuilder
	for _, indexed := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		event := indexed.Event
		identity := workerEventIdentity(event)
		if identity != "" {
			if seen[identity] {
				continue
			}
			seen[identity] = true
		}
		switch {
		case event.Type == string(team.EventDerivedForkCreated):
			// A derived branch keeps the parent's attempts as historical
			// evidence. Its current worker hub starts at the native boundary.
			clear(createdRun)
			clear(current)
			clear(dispatchFallbacks)
			clear(pending)
			attempts = nil
		case event.Type == string(team.EventTaskCreated):
			if _, ok := createdRun[event.TaskID]; !ok {
				createdRun[event.TaskID] = event.RunID
			}
			current[event.TaskID].recordTaskCreated()
		case taskLifecycleEvents[event.Type]:
			var payload lifecyclePayload
			if json.Unmarshal(event.Payload, &payload) != nil {
				continue
			}
			if event.Type == string(team.EventTaskStarted) && payload.DispatchAttempt != nil && *payload.DispatchAttempt > 0 {
				dispatchAttempt := *payload.DispatchAttempt
				if dispatchAttempt == 1 {
					dispatchFallbacks[event.TaskID] = 0
					delete(pending, event.TaskID)
				}
				runID := createdRun[event.TaskID]
				if runID == "" {
					runID = event.RunID
				}
				b := &attemptBuilder{ordinal: indexed.Ordinal, view: WorkerAttemptView{
					AttemptKey: workerAttemptKey(event.RunID, event.TaskID, event.ID),
					RunID:      runID, InvocationRunID: event.RunID, TaskID: event.TaskID, Agent: payload.Agent,
					StartedEventID: event.ID, Attempt: dispatchAttempt, OccurrenceAttempt: payload.Attempt,
					StartedAt: parseEventTime(event.Timestamp),
				}}
				if fallback, ok := pending[event.TaskID]; ok && fallback.fromAttempt+1 == dispatchAttempt {
					b.fallbackTo, b.fallbackIndex = fallback.to, fallback.index
					delete(pending, event.TaskID)
				}
				b.inheritReceipts(current[event.TaskID])
				b.view.FallbackCount = dispatchFallbacks[event.TaskID]
				b.view.RetryCount = max(dispatchAttempt-1-b.view.FallbackCount, 0)
				current[event.TaskID] = b
				attempts = append(attempts, b)
			}
			b := current[event.TaskID]
			if b == nil {
				continue
			}
			if b.view.Agent == "" {
				b.view.Agent = payload.Agent
			}
			b.lastEventType, b.lastStatus = event.Type, payload.Status
			b.recordOwnLifecycle(payload)
			if isTerminalWorkerStatus(payload.Status) {
				b.finished = parseEventTime(event.Timestamp)
			}
			if payload.FailureEvent != nil && payload.FailureEvent.FailureClass != "" {
				b.view.FailureClass = string(payload.FailureEvent.FailureClass)
			}
			if receipt := payload.ExecutionReceipt; receipt != nil && receipt.Attempt == b.view.Attempt {
				copied := *receipt
				b.eventReceipt = &copied
			}
		case attemptWorldEventStates[event.Type] != "":
			b := current[event.TaskID]
			var payload attemptWorldPayload
			if b == nil || event.Attempt != b.view.Attempt || json.Unmarshal(event.Payload, &payload) != nil {
				continue
			}
			b.view.AttemptWorldID = payload.WorldID
			b.worldState = attemptWorldEventStates[event.Type]
			b.lastEventType = event.Type
		case event.Type == string(team.EventExecutionFallbackDecided):
			var payload fallbackPayload
			if json.Unmarshal(event.Payload, &payload) != nil {
				continue
			}
			if b := current[event.TaskID]; b != nil && payload.FromAttempt == b.view.Attempt {
				b.lastEventType = event.Type
			}
			dispatchFallbacks[event.TaskID]++
			pending[event.TaskID] = pendingFallback{fromAttempt: payload.FromAttempt, to: payload.ToTarget, index: payload.CandidateIndex}
		case event.Type == string(team.EventTaskResultCollectionCheckpointed):
			projectCollectionEvent(current[event.TaskID], event)
		}
	}

	projected := make([]lifecycleAttempt, 0, len(attempts))
	for _, b := range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		projected = append(projected, lifecycleAttempt{
			view:            b.finish(byTask[b.view.TaskID], current[b.view.TaskID] == b, now),
			lifecycleStatus: b.ownStatus, failureClass: b.ownFailureClass, closed: b.closed, target: b.dispatchTarget(),
			priorReceipts: b.priorReceipts, ownReceipts: b.ownReceipts,
		})
	}
	sort.SliceStable(projected, func(i, j int) bool {
		left, right := projected[i].view, projected[j].view
		if left.TaskID != right.TaskID {
			return taskIDLess(left.TaskID, right.TaskID)
		}
		if left.OccurrenceAttempt != right.OccurrenceAttempt {
			return left.OccurrenceAttempt < right.OccurrenceAttempt
		}
		return false // keep event order for attempts of the same occurrence
	})
	return projected, nil
}

// recordOwnLifecycle keeps the status, failure class and receipts of a task
// event that belongs to the attempt's dispatch. An event of a later occurrence
// closes the attempt instead.
func (b *attemptBuilder) recordOwnLifecycle(payload lifecyclePayload) {
	if payload.Attempt > b.view.OccurrenceAttempt && b.view.OccurrenceAttempt > 0 {
		b.closed = true
	}
	if b.closed {
		return
	}
	receipts := payload.ExecutionReceipts
	if payload.ExecutionReceipt != nil {
		receipts = append(receipts[:len(receipts):len(receipts)], *payload.ExecutionReceipt)
	}
	for _, receipt := range receipts {
		b.noteReceipt(receipt)
	}
	b.started = true
	b.ownStatus = payload.Status
	if !payload.ExecutionTarget.IsZero() {
		b.ownTarget = payload.ExecutionTarget.String()
	}
	if payload.FailureEvent != nil && payload.FailureEvent.FailureClass != "" {
		b.ownFailureClass = string(payload.FailureEvent.FailureClass)
	}
}

// dispatchTarget is the execution target the attempt's own events recorded:
// the fallback target it was dispatched to, otherwise the target its task
// events carried while it was open.
func (b *attemptBuilder) dispatchTarget() string {
	if b.fallbackTo != nil {
		return b.fallbackTo.String()
	}
	return b.ownTarget
}

// noteReceipt files a receipt version seen in the attempt's events. The
// event that starts the attempt still carries the receipts of earlier
// dispatches, so those are prior. A receipt that appears later, or whose
// version changed since the start, was recorded by this attempt: a redispatch
// of the same model execution replaces the earlier dispatch's receipt under
// the same identity.
func (b *attemptBuilder) noteReceipt(receipt team.ExecutionReceipt) {
	if b.closed {
		return
	}
	key, version := attemptReceiptKey(receipt.RunID, receipt.TaskID, receipt.Attempt, receipt.ModelExecutionID), receiptVersion(receipt)
	if b.seenReceipts == nil {
		b.priorReceipts, b.seenReceipts, b.ownReceipts = make(map[string]string), make(map[string]string), make(map[string]bool)
	}
	b.seenReceipts[key] = version
	if !b.started {
		b.priorReceipts[key] = version
	} else if prior, ok := b.priorReceipts[key]; !ok || prior != version {
		b.ownReceipts[key] = true
	}
}

// receiptVersion identifies one recorded state of a receipt. An unhashable
// receipt has the empty version, which never counts as a change.
func receiptVersion(receipt team.ExecutionReceipt) string {
	version, err := auditverify.HashExecutionReceipt(receipt)
	if err != nil {
		return ""
	}
	return version
}

// inheritReceipts starts the attempt from the receipt versions the task's
// previous attempt last saw.
func (b *attemptBuilder) inheritReceipts(previous *attemptBuilder) {
	if previous == nil || previous.seenReceipts == nil {
		return
	}
	b.priorReceipts, b.seenReceipts, b.ownReceipts = maps.Clone(previous.seenReceipts), maps.Clone(previous.seenReceipts), make(map[string]bool)
}

// recordTaskCreated applies a task_created event to the attempt open for that
// task, if any. After a dispatch started, task_created is a reset (for retry
// or for resume): the dispatch is over and the next start is a new attempt.
func (b *attemptBuilder) recordTaskCreated() {
	if b != nil {
		b.closed = true
	}
}

func workerEventIdentity(event team.RunEvent) string {
	if event.ID != "" {
		return event.ID
	}
	if event.IdempotencyKey != "" {
		return event.BranchID + "\x00" + event.IdempotencyKey
	}
	return ""
}

func projectCollectionEvent(builder *attemptBuilder, event team.RunEvent) {
	var payload struct {
		Receipt team.ExecutionReceipt `json:"execution_receipt"`
	}
	if builder == nil || json.Unmarshal(event.Payload, &payload) != nil {
		return
	}
	receipt := payload.Receipt
	checkpoint := receipt.ResultCollection
	if checkpoint == nil || receipt.Attempt != builder.view.Attempt || receipt.TaskID != event.TaskID || receipt.RunID != builder.view.InvocationRunID {
		return
	}
	// The attempt recorded this receipt whether or not the hub shows it: a
	// fanout leaf's checkpoint is its own receipt on the task, not the
	// attempt's collection state.
	builder.noteReceipt(receipt)
	if checkpoint.FanoutLeaf {
		return
	}
	if prior := builder.eventReceipt; prior != nil && prior.ResultCollection != nil && prior.ResultCollection.Revision >= checkpoint.Revision {
		return
	}
	builder.eventReceipt = &receipt
}

func (b *attemptBuilder) finish(todo *team.TodoItem, latest bool, now time.Time) WorkerAttemptView {
	view := b.view
	receipt := b.receiptFrom(todo)
	status := b.lastStatus
	if latest && todo != nil {
		status = todo.Status
	}
	view.TaskStatus = string(status)
	view.AttemptWorldState = b.worldState
	view.WorkspaceMode = string(agent.WorkerWorkspaceShared)
	if todo != nil {
		if todo.WorkerWorkspace != nil && todo.WorkerWorkspace.EffectiveMode == agent.WorkerWorkspaceIsolated {
			view.WorkspaceMode = string(agent.WorkerWorkspaceIsolated)
		}
		if todo.ExecutionRoute != nil {
			view.RouteName = todo.ExecutionRoute.Name
		}
		if todo.ResultContract != nil {
			view.ResultContractID = todo.ResultContract.ID
		}
	}
	switch {
	case receipt != nil && !receipt.ExecutionTarget.IsZero():
		view.ExecutionTarget = receipt.ExecutionTarget.String()
	case b.fallbackTo != nil:
		view.ExecutionTarget = b.fallbackTo.String()
	case todo != nil && !todo.ExecutionTarget.IsZero():
		view.ExecutionTarget = todo.ExecutionTarget.String()
	}
	switch {
	case receipt != nil && receipt.CandidateIndex != nil:
		index := *receipt.CandidateIndex
		view.CandidateIndex = &index
	case b.fallbackIndex != nil:
		index := *b.fallbackIndex
		view.CandidateIndex = &index
	case todo != nil && todo.ExecutionRoute != nil && b.fallbackTo == nil:
		index := 0
		view.CandidateIndex = &index
	}
	if receipt != nil {
		if receipt.Usage != nil {
			usage := *receipt.Usage
			view.Usage = &usage
		}
		if receipt.ResultContractID != "" {
			view.ResultContractID = receipt.ResultContractID
		}
		view.ResultValidation = string(receipt.ResultValidation)
	}
	// The attempt ends at its terminal lifecycle event, or, for an attempt a
	// retry superseded, when its receipt was written.
	finished := b.finished
	if finished.IsZero() && receipt != nil {
		finished = receipt.FinishedAt
	}
	view.FinishedAt = finished
	switch {
	case !view.StartedAt.IsZero() && !finished.IsZero() && !finished.Before(view.StartedAt):
		view.DurationMillis = finished.Sub(view.StartedAt).Milliseconds()
	case latest && !view.StartedAt.IsZero() && !isTerminalWorkerStatus(status) && now.After(view.StartedAt):
		view.DurationMillis = now.Sub(view.StartedAt).Milliseconds()
	}
	if latest && view.FailureClass == "" && todo != nil && todo.FailureEvent != nil && isFailedWorkerStatus(status) {
		view.FailureClass = string(todo.FailureEvent.FailureClass)
	}
	view.Activity = b.activity(status, latest, receipt != nil)
	projectResultCollection(&view, receipt, latest, status)
	return view
}

func projectResultCollection(view *WorkerAttemptView, receipt *team.ExecutionReceipt, latest bool, status team.TaskStatus) {
	if receipt != nil {
		view.WorkStopReason = receipt.WorkStopReason
		view.ToolLoop = receipt.ToolLoop.Clone()
	}
	if receipt == nil || receipt.ResultCollection == nil {
		return
	}
	checkpoint := receipt.ResultCollection
	view.ResultCollectionState = string(checkpoint.State)
	view.ResultCollectionTurns = checkpoint.TurnsUsed
	view.ResultCollectionLimit = checkpoint.TurnLimit
	view.ResultCollectionFailure = string(checkpoint.FailureReason)
	if receipt.RepairProvenance != nil {
		for _, grant := range receipt.RepairProvenance.OperatorGrants {
			if a := grant.Recovery; a != nil {
				view.ResultRecovery = string(a.Disposition)
				view.ResultRecoveryOriginalReason = string(a.OriginalReason)
				view.ResultRecoveryFingerprint = a.Fingerprint
			}
		}
	}
	if latest && !isTerminalWorkerStatus(status) && checkpoint.State != team.ResultCollectionCommitted {
		view.Activity = WorkerActivityResultCollection
	}
}

// receiptFrom finds the attempt's receipt on the current todo, matched by
// its identity, falling back to the receipt its lifecycle events carried.
func (b *attemptBuilder) receiptFrom(todo *team.TodoItem) *team.ExecutionReceipt {
	if todo != nil {
		var candidates []*team.ExecutionReceipt
		for i := range todo.ExecutionReceipts {
			receipt := &todo.ExecutionReceipts[i]
			if receipt.Attempt != b.view.Attempt || (receipt.OccurrenceAttempt != 0 && receipt.OccurrenceAttempt != b.view.OccurrenceAttempt) {
				continue
			}
			if receipt.RunID == b.view.InvocationRunID {
				if eventReceipt := b.eventReceipt; eventReceipt != nil && eventReceipt.ResultCollection != nil && (receipt.ResultCollection == nil || eventReceipt.ResultCollection.Revision > receipt.ResultCollection.Revision) {
					return eventReceipt
				}
				return receipt
			}
			candidates = append(candidates, receipt)
		}
		// Without a run match, only an unambiguous receipt is used.
		if len(candidates) == 1 && candidates[0].RunID == "" {
			return candidates[0]
		}
	}
	return b.eventReceipt
}

func (b *attemptBuilder) activity(status team.TaskStatus, latest, hasReceipt bool) string {
	if !latest {
		return WorkerActivityTerminal
	}
	switch {
	case status == team.TaskPending || status == team.TaskPlanned:
		return WorkerActivityQueued
	case b.lastEventType == string(team.EventExecutionFallbackDecided):
		return WorkerActivityFallback
	case b.worldState == "applying":
		return WorkerActivityIntegrating
	case status == team.TaskProtocolIncomplete:
		return WorkerActivityResultRepair
	case status == team.TaskVerifying:
		return WorkerActivityVerifying
	case status == team.TaskInProgress && !hasReceipt:
		return WorkerActivityRunning
	case isTerminalWorkerStatus(status) || status == team.TaskPaused:
		return WorkerActivityTerminal
	}
	return WorkerActivityUnknown
}

func isTerminalWorkerStatus(status team.TaskStatus) bool {
	switch status {
	case team.TaskDone, team.TaskError, team.TaskBlocked, team.TaskSkipped:
		return true
	}
	return false
}

func isFailedWorkerStatus(status team.TaskStatus) bool {
	return status == team.TaskError || status == team.TaskBlocked
}

func workerAttemptKey(runID, taskID, eventID string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + taskID + "\x00" + eventID))
	return hex.EncodeToString(sum[:])[:16]
}

func parseEventTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// taskIDLess orders numeric task IDs numerically and everything else
// lexically after them.
func taskIDLess(a, b string) bool {
	an, aerr := strconv.Atoi(a)
	bn, berr := strconv.Atoi(b)
	switch {
	case aerr == nil && berr == nil:
		return an < bn
	case aerr == nil:
		return true
	case berr == nil:
		return false
	}
	return a < b
}

// WorkerHubSummary is the run-level worker counters shown beside the
// attempts. It projects RunMetrics fields owned by the phases that count
// them and defines no counter of its own; Attempts counts the views.
type WorkerHubSummary struct {
	Attempts                           int            `json:"attempts"`
	StructuredResultValidationFailures int            `json:"structured_result_validation_failures"`
	IsolatedAttemptsTotal              int            `json:"isolated_attempts_total"`
	AttemptWorkspaceConflictsTotal     int            `json:"attempt_workspace_conflicts_total"`
	AttemptWorldsOrphanRemoved         int            `json:"attempt_worlds_orphan_removed"`
	WorkerFallbacksTotal               int            `json:"worker_fallbacks_total"`
	WorkerFallbacksByClass             map[string]int `json:"worker_fallbacks_by_class,omitempty"`
}

// SummarizeWorkerAttempts builds the hub summary. A nil metrics leaves the
// run counters at zero.
func SummarizeWorkerAttempts(views []WorkerAttemptView, metrics *team.RunMetrics) WorkerHubSummary {
	summary := WorkerHubSummary{Attempts: len(views)}
	if metrics == nil {
		return summary
	}
	summary.StructuredResultValidationFailures = metrics.StructuredResultValidationFailures
	summary.IsolatedAttemptsTotal = metrics.IsolatedAttemptsTotal
	summary.AttemptWorkspaceConflictsTotal = metrics.AttemptWorkspaceConflictsTotal
	summary.AttemptWorldsOrphanRemoved = metrics.AttemptWorldsOrphanRemoved
	summary.WorkerFallbacksTotal = metrics.WorkerFallbacksTotal
	for class, count := range metrics.WorkerFallbacksByClass {
		if summary.WorkerFallbacksByClass == nil {
			summary.WorkerFallbacksByClass = make(map[string]int)
		}
		summary.WorkerFallbacksByClass[string(class)] = count
	}
	return summary
}

// WorkerAttempts is the hub's data: the projected attempts and the summary.
type WorkerAttempts struct {
	Attempts []WorkerAttemptView `json:"attempts"`
	Summary  WorkerHubSummary    `json:"summary"`
}

// LoadWorkerAttempts reads the active branch lineage of a workspace and
// projects its worker attempts, with todos replayed from the same events.
// It is read-only. A workspace without events has no attempts.
func LoadWorkerAttempts(ctx context.Context, workspace string, metrics *team.RunMetrics, now time.Time) (WorkerAttempts, error) {
	lineage, err := LoadLineage(ctx, InspectQuery{Workspace: workspace})
	if err != nil {
		return WorkerAttempts{}, err
	}
	events := make([]team.RunEvent, 0, len(lineage.Events))
	for _, indexed := range lineage.Events {
		events = append(events, indexed.Event)
	}
	todos, err := team.ReplayTodoList(events)
	if err != nil {
		return WorkerAttempts{}, fmt.Errorf("%w: replay worker tasks: %v", ErrIntegrity, err)
	}
	return ProjectWorkerHub(todos, lineage.Events, metrics, now), nil
}

// ProjectWorkerHub is the single projection every hub surface (CLI, TUI,
// report) renders: the attempts and their summary.
func ProjectWorkerHub(todos []*team.TodoItem, events []IndexedEvent, metrics *team.RunMetrics, now time.Time) WorkerAttempts {
	attempts := ProjectWorkerAttempts(todos, events, now)
	return WorkerAttempts{Attempts: attempts, Summary: SummarizeWorkerAttempts(attempts, metrics)}
}
