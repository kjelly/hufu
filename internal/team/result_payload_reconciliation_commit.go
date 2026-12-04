package team

import (
	"bytes"
	"context"
	"database/sql"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strconv"

	"github.com/kjelly/hufu/internal/runtimestore"
)

// AssessResultPayloadReconciliation validates a detached active-branch replay.
// The operator attests the approved symbol by selecting its exact public bytes.
func (c *Coordinator) AssessResultPayloadReconciliation(ctx context.Context, source *ResumeSource, taskID string, attempt int, public ResultPayloadPublicSource) (*ResultPayloadReconciliation, error) {
	plan, _, err := c.assessResultPayloadReconciliation(ctx, source, taskID, attempt, public)
	return plan, err
}

func (c *Coordinator) assessResultPayloadReconciliation(ctx context.Context, source *ResumeSource, taskID string, attempt int, public ResultPayloadPublicSource) (*ResultPayloadReconciliation, *TaskResult, error) {
	if c == nil || c.session == nil || c.eventStore != nil || c.executionRunID != "" || source == nil || source.Session == nil ||
		source.workspace != c.session.Workspace || source.BranchID != source.activeBranch || attempt <= 0 || taskID == "" {
		return nil, nil, fmt.Errorf("accepted payload reconciliation requires an exact active workspace, task and attempt")
	}
	if digest, err := collectionDigest(source.Session); err != nil || digest != source.sessionSHA256 {
		return nil, nil, errResultCollectionStale
	}
	if err := validateResumeCheckpointProjection(source); err != nil {
		return nil, nil, err
	}
	if err := c.prepareRecoveryValidation(source.Session.ExecutionPolicySnapshot); err != nil {
		return nil, nil, err
	}
	if matched, err := c.executionPolicySnapshotMatchesCurrent(source.Session.ExecutionPolicySnapshot); err != nil || !matched {
		return nil, nil, c.executionPolicySnapshotDriftError(source.Session.ExecutionPolicySnapshot)
	}
	store, err := OpenEventStoreReadOnly(c.session.Workspace)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = store.Close() }()
	if events, err := store.ReadEvents(); err != nil || len(events) == 0 || events[len(events)-1].ID != source.eventHead || events[len(events)-1].Hash != source.eventHash {
		return nil, nil, ErrEventHeadChanged
	}
	restore := c.installResumeValidationSource(source, store)
	defer restore()
	return c.assessActivePayloadReconciliation(ctx, source, taskID, attempt, public)
}

func (c *Coordinator) assessActivePayloadReconciliation(ctx context.Context, source *ResumeSource, taskID string, attempt int, public ResultPayloadPublicSource) (*ResultPayloadReconciliation, *TaskResult, error) {
	item := c.todoItemByID(taskID)
	var history payloadReconciliationEvents
	for _, event := range source.lineage {
		if event.TaskID == taskID {
			history.observe(event)
		}
	}
	plan, original, symbol, err := acceptedPayloadReconciliationCandidate(item, history, public)
	if err != nil {
		return nil, nil, err
	}
	if plan.Attempt != attempt || plan.BranchID != source.BranchID {
		return nil, nil, errResultCollectionStale
	}
	ctx = c.withWorksetManifestValidation(ctx)
	if err := c.verifyPayloadReconciliationSources(ctx, item, original, public, symbol); err != nil {
		return nil, nil, err
	}
	repaired := cloneTodoItem(item)
	repaired.TypedResult.StructuredPayload.Value = bytes.Clone(original.StructuredPayload.Value)
	if err := c.taskTracker.TodoList().TryApplyProjectedItem(repaired); err != nil {
		return nil, nil, err
	}
	snapshot := c.RunInputSnapshot()
	if snapshot == nil || ValidateRunInputSnapshot(snapshot) != nil {
		return nil, nil, fmt.Errorf("reconciliation requires the original frozen inputs")
	}
	for _, accepted := range c.taskTracker.TodoList().Items() {
		if accepted != nil && !IsPrimaryOccurrence(accepted) && accepted.Status == TaskDone {
			if err := c.validateCompletedResumeEvidence(ctx, accepted, snapshot); err != nil {
				return nil, nil, err
			}
		}
	}
	plan.JournalHeadID = source.eventHead
	plan.JournalHeadSHA256 = source.eventHash
	plan.PlanSHA256, err = plan.fingerprint()
	return plan, repaired.TypedResult, err
}

func (c *Coordinator) verifyPayloadReconciliationSources(ctx context.Context, item *TodoItem, original *TaskResult, public ResultPayloadPublicSource, symbol string) error {
	cp := currentResultCollection(item)
	work, err := c.loadCollectionWork(ctx, item, cp)
	if err != nil {
		return err
	}
	sealed, err := c.readAcceptedCollectionResult(ctx, item, cp)
	if err != nil || !sameCanonicalEvidence(sealed, original) || !redactionStableJSON(original.StructuredPayload.Value) {
		return fmt.Errorf("original payload differs from the sealed accepted result or current redaction: %w", errResultCollectionStale)
	}
	ctx, err = c.collectionReadContext(ctx, item, cp, work)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, resultCollectionAdmissionKey{}, cp)
	if err := c.validateRequiredArtifactReadSubmission(ctx, item.ID); err != nil {
		return err
	}
	binding, err := c.verifiedResultWorksetBinding(ctx, item.ID)
	if err != nil {
		return err
	}
	ref, ok := payloadPublicSourceArtifact(binding, public)
	if !ok {
		return errResultCollectionStale
	}
	raw, err := c.readDecisionArtifact(ctx, ref, resultPayloadMaxBytes)
	if err != nil {
		return err
	}
	start, end := public.Range.Start, public.Range.End
	if end > int64(len(raw)) || string(raw[start:end]) != symbol ||
		start > 0 && publicSymbolByte(raw[start-1]) || end < int64(len(raw)) && publicSymbolByte(raw[end]) {
		return fmt.Errorf("attested public range does not contain the exact source symbol")
	}
	return nil
}

// ApplyResultPayloadReconciliation requires the caller to own the managed
// workspace lease. The proof and session projection become durable together.
func (c *Coordinator) ApplyResultPayloadReconciliation(ctx context.Context, source *ResumeSource, runID, taskID string, attempt int, public ResultPayloadPublicSource, expectedPlan string) (*ResultPayloadReconciliation, error) {
	if c == nil || c.session == nil || !c.session.Scope.Managed || c.session.WorkspaceLease == nil {
		return nil, fmt.Errorf("accepted payload reconciliation requires the active managed workspace lease")
	}
	plan, repaired, err := c.assessResultPayloadReconciliation(ctx, source, taskID, attempt, public)
	if err != nil {
		return nil, err
	}
	if plan.RunID != runID || !validCollectionDigest(expectedPlan) || plan.PlanSHA256 != expectedPlan {
		return nil, fmt.Errorf("accepted payload reconciliation plan or run changed: %w", errResultCollectionStale)
	}
	es, err := OpenEventStore(source.workspace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = es.Close() }()
	before, exists, err := runtimestore.GetDocument(ctx, es.store.DB(), runtimestore.DocumentSession)
	if err != nil || !exists {
		return nil, fmt.Errorf("read session checkpoint for reconciliation: %w", errResultCollectionStale)
	}
	var checkpoint SessionData
	if err := jsonv1.Unmarshal(before, &checkpoint); err != nil {
		return nil, err
	}
	index := slices.IndexFunc(checkpoint.Tasks, func(item *TodoItem) bool { return item != nil && item.ID == taskID })
	if index < 0 {
		return nil, errResultCollectionStale
	}
	item := checkpoint.Tasks[index]
	if !sameResumeTaskEvidence(item, todoItemByID(source.Session.Tasks, taskID)) {
		return nil, fmt.Errorf("active checkpoint differs from the accepted result projection: %w", errResultCollectionStale)
	}
	value := repaired.StructuredPayload.Value
	body, err := patchReconciledPayload(before, "tasks", index, plan, value)
	if err != nil {
		return nil, err
	}
	if err := appendReconciledPayloadProjection(ctx, es, plan, before, body, value); err != nil {
		return nil, err
	}
	return plan, nil
}

func appendReconciledPayloadProjection(ctx context.Context, es *EventStore, plan *ResultPayloadReconciliation, before, after, value []byte) error {
	payload, err := json.Marshal(plan, json.Deterministic(true))
	if err != nil {
		return err
	}
	event := RunEvent{Type: string(EventTaskResultPayloadReconciled), BranchID: plan.BranchID, RunID: plan.RunID, Actor: "operator", TaskID: plan.TaskID,
		Attempt: plan.Attempt, IdempotencyKey: "reconcile-result-payload:" + plan.PlanSHA256, Payload: payload}
	_, err = es.appendEventsWithProjection(ctx, []RunEvent{event}, &plan.JournalHeadID, func(ctx context.Context, tx *sql.Tx) error {
		if es.lastHash != plan.JournalHeadSHA256 {
			return ErrEventHeadChanged
		}
		current, exists, err := runtimestore.GetDocument(ctx, tx, runtimestore.DocumentSession)
		if err != nil || !exists || !bytes.Equal(current, before) {
			return fmt.Errorf("session checkpoint changed during reconciliation: %w", errResultCollectionStale)
		}
		if err := patchReconciledBranchProjection(ctx, tx, plan, value); err != nil {
			return err
		}
		return runtimestore.PutDocument(ctx, tx, runtimestore.DocumentSession, after)
	})
	return err
}

func patchReconciledBranchProjection(ctx context.Context, tx *sql.Tx, plan *ResultPayloadReconciliation, value []byte) error {
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT b.state FROM session_tree_head h JOIN session_branches b ON b.id = h.active_branch
WHERE h.id = 1 AND h.active_branch = ?`, plan.BranchID).Scan(&raw); err != nil {
		return fmt.Errorf("read active branch projection for reconciliation: %w", err)
	}
	var branch BranchState
	if err := jsonv1.Unmarshal(raw, &branch); err != nil {
		return err
	}
	index := slices.IndexFunc(branch.TaskPlan, func(item *TodoItem) bool { return item != nil && item.ID == plan.TaskID })
	if index < 0 {
		return nil // The cached task plan is optional. Canonical replay owns the task.
	}
	item := branch.TaskPlan[index]
	receipt := item.ExecutionReceipt
	if item.Status != TaskDone || receipt == nil || receipt.RunID != plan.RunID || receipt.Attempt != plan.Attempt {
		return nil
	}
	digest, err := collectionDigest(receipt)
	if err != nil {
		return err
	}
	if digest != plan.ReceiptSHA256 || item.TypedResult == nil || item.TypedResult.StructuredPayload == nil ||
		sha256HexBytes(item.TypedResult.StructuredPayload.Value) == plan.AcceptedSHA256 {
		return nil
	}
	patched, err := patchReconciledPayload(raw, "task_plan", index, plan, value)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE session_branches SET state = ? WHERE id = ?`, patched, plan.BranchID)
	return err
}

func patchReconciledPayload(document []byte, tasksField string, index int, plan *ResultPayloadReconciliation, value []byte) ([]byte, error) {
	if !jsontext.Value(document).IsValid() || sha256HexBytes(value) != plan.AcceptedSHA256 {
		return nil, errResultCollectionStale
	}
	start, end, err := rawJSONMemberRange(document, []string{tasksField, strconv.Itoa(index), "typed_result", "structured_payload", "value"})
	if err != nil {
		return nil, err
	}
	previous := jsontext.Value(bytes.Clone(document[start:end]))
	if err := previous.Compact(); err != nil || sha256HexBytes(previous) != plan.ProjectedSHA256 {
		return nil, errResultCollectionStale
	}
	patched := make([]byte, 0, len(document)-(end-start)+len(value))
	patched = append(patched, document[:start]...)
	patched = append(patched, value...)
	return append(patched, document[end:]...), nil
}

// rawJSONMemberRange locates a value without serializing any neighboring data.
// Callers validate the document's JSON and unique names before selecting it.
func rawJSONMemberRange(document []byte, path []string) (int, int, error) {
	if len(path) == 0 {
		return 0, len(document), nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(document))
	open, err := dec.ReadToken()
	if err != nil || open.Kind() != '{' && open.Kind() != '[' {
		return 0, 0, errResultCollectionStale
	}
	for i := 0; dec.PeekKind() != '}' && dec.PeekKind() != ']'; i++ {
		key := strconv.Itoa(i)
		if open.Kind() == '{' {
			name, err := dec.ReadToken()
			if err != nil {
				return 0, 0, err
			}
			key = name.String()
		}
		value, err := dec.ReadValue()
		if err != nil {
			return 0, 0, err
		}
		if key == path[0] {
			offset := int(dec.InputOffset()) - len(value)
			start, end, err := rawJSONMemberRange(value, path[1:])
			return offset + start, offset + end, err
		}
	}
	return 0, 0, errResultCollectionStale
}
