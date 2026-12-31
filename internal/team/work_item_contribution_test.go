package team

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type contributionFixture struct {
	c      *Coordinator
	ctx    context.Context
	lease  WorkItemLease
	delta  *AttemptWorkspaceDelta
	checks *normalizedCompletionCheckpoint
}

func newContributionFixture(t *testing.T, root string) contributionFixture {
	t.Helper()
	c := newTestCoordinator(t, withCoordinatorWorkspace(root))
	store, err := NewEventStore(root, c.executionRunID, "session")
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	delta := computeAttemptWorkspaceDelta("world", attemptManifest{}, attemptManifest{"file": {Path: "file", Kind: AttemptEntryFile, SHA256: sha256HexBytes([]byte("a")), Size: 1}})
	task := TaskDef{
		ContractID: "contract", ContractHash: "hash", Verify: "check", RunInputSnapshotHash: "input",
		WorkItem: &WorkItemBinding{
			WorkItemID: "deliverable", OwnershipMode: WorkItemOwnershipWriter, BaselineDigest: delta.BaselineDigest,
			Dependencies: []WorkItemDependency{{TaskID: "source", Digest: "frozen"}},
		},
	}
	binding, err := c.admittedWorkItemBinding(task)
	if err != nil {
		t.Fatal(err)
	}
	item := &TodoItem{ID: "writer", Agent: "worker", OccurrenceRevision: 2,
		Status: TaskVerifying, WorkItem: binding, Verify: task.Verify,
		ContractID: task.ContractID, ContractHash: task.ContractHash, RunInputSnapshotHash: task.RunInputSnapshotHash}
	return verifiedContributionFixture(t, c, item, delta)
}

func verifiedContributionFixture(t *testing.T, c *Coordinator, item *TodoItem, delta *AttemptWorkspaceDelta) contributionFixture {
	t.Helper()
	checks := verifiedPhaseResult(t, c, item, delta)
	c.taskTracker.TodoList().AddReserved([]*TodoItem{item})
	lease, err := c.workItemOwnershipRegistry().Claim(WorkItemClaimRequest{RunID: c.executionRunID, BranchID: "main", TaskID: item.ID,
		Binding: item.WorkItem, OwnerAgent: item.Agent, DispatchID: "dispatch", OccurrenceRevision: item.OccurrenceRevision - 1, Attempt: item.Retries + 1})
	if err != nil {
		t.Fatal(err)
	}
	return contributionFixture{c, withWorkItemLease(t.Context(), lease), lease, delta, checks}
}

func (f contributionFixture) stage() (*stagedContribution, error) {
	return f.c.stageContribution(f.ctx, f.delta)
}

func (f contributionFixture) assertRecords(t *testing.T, want int) {
	t.Helper()
	events, err := f.c.eventStore.ReadEvents()
	if err != nil || len(events) != want {
		t.Fatalf("events=%d want=%d err=%v", len(events), want, err)
	}
	rows, err := readTaskJournalRecords(t.Context(), f.c.eventStore.store.DB())
	if err != nil || len(rows) != want {
		t.Fatalf("rows=%d want=%d err=%v", len(rows), want, err)
	}
	if want == 0 {
		return
	}
	var row journalRecord
	var stage stagedContribution
	if json.Unmarshal(rows[0], &row) != nil || json.Unmarshal(events[0].Payload, &stage) != nil ||
		row.Op != string(EventContributionStaged) || row.TypedResult != nil ||
		!sameCanonicalEvidence(&stage, row.StagedContribution) || stage.BindingDigest != f.lease.BindingDigest ||
		!validCollectionDigest(stage.LeaseSHA256) || stage.DeltaDigest != f.delta.Digest {
		t.Fatal("journal diverged from staged evidence")
	}
	if item := f.c.todoItemByID(f.lease.TaskID); item.Status != TaskVerifying || item.TypedResult == nil {
		t.Fatal("staging accepted a task")
	}
	if _, _, ok := f.c.workItemOwnershipRegistry().LatestResult(f.lease.WorkItemID); ok {
		t.Fatal("staging published a result")
	}
}

func TestWorkItemContributionRecovery(t *testing.T) {
	for _, failure := range []string{"none", "before commit", "after commit"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			f := newContributionFixture(t, root)
			switch failure {
			case "before commit":
				if _, err := f.c.eventStore.store.DB().Exec("CREATE TEMP TRIGGER interrupt BEFORE INSERT ON task_journal BEGIN SELECT RAISE(ABORT, 'interrupt'); END"); err != nil {
					t.Fatal(err)
				}
			case "after commit":
				f.c.eventStore.commitHook = func() error { return errors.New("lost acknowledgement") }
			}
			first, err := f.stage()
			if (err != nil) != (failure != "none") {
				t.Fatalf("first stage: %v", err)
			}
			if err := f.c.eventStore.Close(); err != nil {
				t.Fatal(err)
			}
			store := mustArtifactStore(t, root)
			refs, err := store.ListByTask(t.Context(), f.lease.TaskID)
			if err != nil || len(refs) != 1 {
				t.Fatalf("CAS objects=%d err=%v", len(refs), err)
			}
			path := filepath.Join(store.root, "data", refs[0].ID)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			restarted := newContributionFixture(t, root)
			fresh, err := restarted.c.workItemOwnershipRegistry().Reassign(WorkItemClaimRequest{
				RunID: f.lease.RunID, BranchID: "main", TaskID: f.lease.TaskID, OwnerAgent: f.lease.OwnerAgent,
				Binding: restarted.c.todoItemByID(f.lease.TaskID).WorkItem, DispatchID: "new-dispatch",
			})
			if err != nil {
				t.Fatal(err)
			}
			restarted.ctx = withWorkItemLease(t.Context(), fresh)
			item := restarted.c.todoItemByID(f.lease.TaskID)
			recovered, err := restarted.c.lookupContribution(t.Context(), item)
			if err != nil || (recovered == nil) != (failure == "before commit") {
				t.Fatalf("recovered=%v err=%v", recovered, err)
			}
			if recovered == nil {
				restarted.assertRecords(t, 0)
			}
			got, err := restarted.stage()
			if err != nil {
				t.Fatal(err)
			}
			if got.Artifact.ID != refs[0].ID || first != nil && !sameCanonicalEvidence(first, got) || recovered != nil && !sameCanonicalEvidence(recovered, got) {
				t.Fatal("contribution changed across restart")
			}
			again, err := restarted.stage()
			if err != nil || !sameCanonicalEvidence(again, got) {
				t.Fatalf("duplicate stage: %v", err)
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatal("CAS object replaced")
			}
			restarted.assertRecords(t, 1)
			if err := compactTaskJournalIfNeeded(root, 0, time.Now()); err != nil {
				t.Fatal(err)
			}
			if replay, err := restarted.c.lookupContribution(t.Context(), item); err != nil || !sameCanonicalEvidence(replay, got) {
				t.Fatalf("replay after journal compaction: %v", err)
			}
			if err := os.WriteFile(path, []byte("forged"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := restarted.c.lookupContribution(t.Context(), item); err == nil {
				t.Fatal("replay trusted forged artifact")
			}
		})
	}
}

func TestWorkItemContributionRejectsInvalidEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*TodoItem, *contributionFixture)
		want   error
	}{
		{"missing receipt", func(i *TodoItem, _ *contributionFixture) { i.ExecutionReceipt = nil }, errContributionEvidence},
		{"missing verifier", func(i *TodoItem, _ *contributionFixture) { i.ExecutionReceipt.VerifyResult = nil }, errContributionEvidence},
		{"failed check", func(_ *TodoItem, f *contributionFixture) {
			f.checks.Objective.Error = "failed"
			if err := f.checks.save(); err != nil {
				t.Fatal(err)
			}
		}, errContributionEvidence},
		{"attempt", func(i *TodoItem, _ *contributionFixture) { i.ExecutionReceipt.OccurrenceAttempt++ }, errContributionEvidence},
		{"receipt from another run", func(i *TodoItem, _ *contributionFixture) { i.ExecutionReceipt.RunID = "earlier-run" }, errContributionEvidence},
		{"dependency", func(i *TodoItem, _ *contributionFixture) { i.WorkItem.Dependencies[0].Digest = "changed" }, ErrWorkItemInvalidBinding},
		{"contract", func(i *TodoItem, _ *contributionFixture) { i.ContractHash = "changed" }, ErrWorkItemInvalidBinding},
		{"input", func(i *TodoItem, _ *contributionFixture) { i.RunInputSnapshotHash = "changed" }, errContributionEvidence},
		{"delta", func(_ *TodoItem, f *contributionFixture) { f.delta.FinalDigest = "changed" }, errContributionEvidence},
		{"reassigned", func(i *TodoItem, f *contributionFixture) {
			_, err := f.c.workItemOwnershipRegistry().Reassign(WorkItemClaimRequest{Binding: i.WorkItem, TaskID: i.ID, OwnerAgent: i.Agent})
			if err != nil {
				t.Fatal(err)
			}
		}, ErrWorkItemLeaseStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newContributionFixture(t, t.TempDir())
			item := f.c.todoItemByID(f.lease.TaskID)
			tc.change(item, &f)
			if err := f.c.taskTracker.TodoList().TryApplyProjectedItem(item); err != nil {
				t.Fatal(err)
			}
			if _, err := f.stage(); !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			f.assertRecords(t, 0)
		})
	}
}

func TestWorkItemContributionEventRejectsForgery(t *testing.T) {
	f := newContributionFixture(t, t.TempDir())
	s, err := f.stage()
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.c.eventStore.ReadEvents()
	if err != nil || len(events) != 1 {
		t.Fatalf("staging events: %v", err)
	}
	ev := events[0]
	ev.TaskID = "other"
	ev.IdempotencyKey = contributionKey(ev.RunID, ev.TaskID, ev.Attempt)
	if err := f.c.eventStore.Append(ev); !errors.Is(err, errContributionEvidence) {
		t.Fatalf("forged envelope: %v", err)
	}
	ev = events[0]
	s.Artifact.ID = "sha256-" + sha256HexBytes([]byte("forged"))
	ev.Payload, err = json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateEventPayload(ev); !errors.Is(err, errContributionEvidence) {
		t.Fatalf("forged artifact: %v", err)
	}
	f.assertRecords(t, 1)
}

func verifiedPhaseResult(t *testing.T, c *Coordinator, item *TodoItem, delta *AttemptWorkspaceDelta) *normalizedCompletionCheckpoint {
	t.Helper()
	manifest, err := normalizedDeltaDigest(delta)
	if err != nil {
		t.Fatal(err)
	}
	vr := &VerificationResult{Command: item.Verify, EvaluatedAt: time.Unix(123, 0).UTC(), Stdout: "verifier output"}
	item.VerifyResult = vr
	item.ExecutionReceipt = &ExecutionReceipt{RunID: c.executionRunID, TaskID: item.ID, Attempt: 1, OccurrenceAttempt: item.Retries + 1,
		ExecutionWorldID: delta.WorldID, ExitCode: new(0),
		VerifyResult: cloneVerificationResult(vr), RunInputSnapshotHash: item.RunInputSnapshotHash}
	item.TypedResult = &TaskResult{TaskID: item.ID, Agent: item.Agent, Attempt: 1, Source: "submitted", Status: TaskResultStatusSuccess}
	if item.ResultContract == nil {
		item.ResultContract = &ResultContractRef{ID: "result", Normalizer: "normalize", SchemaSHA256: sha256HexBytes([]byte("schema"))}
	}
	r := item.ExecutionReceipt
	r.ProducerID = item.Agent
	r.ResultWorkDispatchID = "dispatch"
	r.ResultWorkOccurrenceRevision = item.OccurrenceRevision - 1
	r.ResultContractID = item.ResultContract.ID
	r.ResultContractSHA256 = item.ResultContract.SchemaSHA256
	r.SubmittedResult = cloneTaskResult(item.TypedResult)
	checks, err := c.loadBoundNormalizedCompletion(item, item.TypedResult, "")
	if err != nil {
		t.Fatal(err)
	}
	if !checks.Objective.Completed {
		outcome := &checks.Objective
		if err := checks.startCheck(&outcome.normalizedCheckOutcome, objectiveVerification); err != nil {
			t.Fatal(err)
		}
		outcome.WorkspaceManifestSHA256 = manifest
		outcome.Result = cloneVerificationResult(vr)
		if err := checks.recordCheck(objectiveVerification, &outcome.normalizedCheckOutcome, ""); err != nil {
			t.Fatal(err)
		}
	}
	return checks
}
