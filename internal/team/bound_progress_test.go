package team

import (
	"fmt"
	"testing"
)

func TestVerifiedBoundProgressPreservesAttemptAccountingAndReplay(t *testing.T) {
	c, store := failureEventCoordinator(t, "bound-progress", "")
	c.sessionData = NewSession()
	c.SetEventJournal(eventStoreJournal{store: store})
	list := c.taskTracker.TodoList()
	ids := list.ReserveIDs(1)
	spec := TodoSpec{Agent: "worker", Desc: "verify bound partition", WorksetBinding: &WorksetBinding{WorksetID: "set-1", ItemKey: "item-1", SourceArtifactID: "manifest-1", SourceSHA256: "manifest-hash"}}
	if _, err := c.admitTaskOccurrence(t.Context(), todoItemFromSpec(spec, ids[0]), ids[0], 1); err != nil {
		t.Fatal(err)
	}
	items, err := c.CommitTaskCreationResolved(t.Context(), []TodoSpec{spec}, ids)
	if err != nil {
		t.Fatal(err)
	}
	task := items[0]
	if err := list.TryUpdateStatusAndOutput(task.ID, TaskInProgress, "verifying workset", ""); err != nil {
		t.Fatal(err)
	}
	task = c.todoItemByID(task.ID)
	value := []byte(`{"finding":"reviewed"}`)
	digest := sha256HexBytes(value)
	task.TypedResult = &TaskResult{TaskID: task.ID, Attempt: 1, Status: TaskResultStatusSuccess, StructuredPayload: &ResultPayload{Value: value, SHA256: digest}}
	task.ExecutionReceipt = &ExecutionReceipt{TaskID: task.ID, RunID: c.executionRunID, Attempt: 1, ExitCode: new(0), TranscriptRef: "transcript-1", ResultPayloadSHA256: digest, ResultValidation: ResultValidationValid, Usage: &ExecutionUsage{ProgressTokens: 25_000}}
	task.VerifyResult = &VerificationResult{ExitCode: 1}
	candidate := *task
	candidate.Status = TaskDone
	if verifiedBoundProgressReceipt(task, &candidate) != nil {
		t.Fatal("failed verification earned progress credit")
	}
	task.VerifyResult = &VerificationResult{ExitCode: 0}
	if err := list.TryApplyProjectedItem(task); err != nil {
		t.Fatal(err)
	}
	c.recordReliabilityUsage("sibling", 1, 10_000)
	c.recordAttemptUsage(task.ID, 1, *task.ExecutionReceipt.Usage)
	if err := c.commitTaskTransitionFromCurrent(t.Context(), task.ID, TaskDone, "verified", "", nil); err != nil {
		t.Fatal(err)
	}
	projected := c.todoItemByID(task.ID)
	at := projected.VerifiedBoundProgressAt
	if at == "" || c.sessionData.LastCriterionProgressAt != at || c.noProgressCounters() != (NoProgressCounters{}) {
		t.Fatalf("first verified completion did not advance: progress=%q counters=%+v", at, c.noProgressCounters())
	}
	c.recordAttemptUsage(task.ID, 1, *task.ExecutionReceipt.Usage)
	c.recordReliabilityUsage("sibling", 1, 12_000)
	if c.noProgressCounters().Tokens != 2_000 || verifiedBoundProgressReceipt(projected, projected) != nil {
		t.Fatalf("completion recharged settled usage or earned duplicate credit: %+v", c.noProgressCounters())
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	replayed := ReduceToSessionData(events)
	if replayed.LastCriterionProgressAt != at || len(replayed.Tasks) != 1 || replayed.Tasks[0].VerifiedBoundProgressAt != at {
		t.Fatalf("replay lost verified progress: progress=%q tasks=%d", replayed.LastCriterionProgressAt, len(replayed.Tasks))
	}
}

func TestVerifiedPartitionsKeepLargeReviewWithinNoProgressBudget(t *testing.T) {
	c := newTestCoordinator(t)
	limits := NoProgressLimits{MaxTokens: 18_000_000}
	for n := range 1_940 {
		taskID := fmt.Sprint(n + 1)
		c.recordReliabilityUsage(taskID, 1, 25_000)
		if got, _ := decideNoProgress(c.noProgressCounters(), limits, true); got != NoProgressContinue {
			t.Fatalf("verified partition %s reached %s with progress between receipts", taskID, got)
		}
		c.resetNoProgressAt("")
	}
	for n := range 1_940 {
		c.recordReliabilityUsage(fmt.Sprint(n+1), 2, 25_000)
	}
	if got, _ := decideNoProgress(c.noProgressCounters(), limits, true); got != NoProgressStop {
		t.Fatalf("usage without verified progress yielded %s", got)
	}
}
