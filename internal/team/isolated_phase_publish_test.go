package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/kjelly/hufu/internal/workspace/versionstore"
)

func TestIsolatedPhaseRequiresPublication(t *testing.T) {
	ctx := t.Context()
	c, g, _, _ := phaseWriterFixture(t, "true")
	s, err := c.freezeIsolatedPhase(ctx, PhaseExecute, g)
	if err != nil {
		t.Fatal(err)
	}
	stagePublishWriter(t, c, s, g[0].item, "file", "first")
	if err := c.CommitTaskTransition(ctx, "writer", TaskVerifying, TaskDone, "", "", nil); !errors.Is(err, errContributionEvidence) {
		t.Fatalf("staged writer without a publication receipt: %v", err)
	}
}

func stagePublishWriter(t *testing.T, c *Coordinator, s *isolatedPhaseSnapshot, item *TodoItem, path, value string) {
	t.Helper()
	ctx := t.Context()
	_, a, err := c.preparePhaseDispatch(ctx, s, item.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer c.closeIsolatedAttempt(ctx, a, "staged")
	writeFixtureFile(t, a.prepared.Root, path, value)
	delta, err := a.world.Delta(ctx, a.prepared)
	if err != nil {
		t.Fatal(err)
	}
	item.ResultContract = &ResultContractRef{ID: "result", SchemaSHA256: digestText("schema")}
	c.session.ResultContracts = map[string]*CompiledResultContract{"result": {ID: "result", SchemaSHA256: item.ResultContract.SchemaSHA256}}
	bindTestNormalizer(t, c, item, &mockNormalizerProvider{})
	f := verifiedContributionFixture(t, c, item, delta)
	if _, err := c.stagePhaseDispatch(f.ctx, s, a); err != nil {
		t.Fatal(err)
	}
}

func completePhaseReview(t *testing.T, c *Coordinator, s *isolatedPhaseSnapshot, reader *TodoItem) {
	t.Helper()
	ctx := t.Context()
	_, a, err := c.preparePhaseDispatch(ctx, s, reader.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { liveAttemptWorlds.Delete(a.worldDir()) })
	reader.Status = TaskDone
	delta, err := a.world.Delta(ctx, a.prepared)
	if err != nil {
		t.Fatal(err)
	}
	verifiedPhaseResult(t, c, reader, delta)
	c.taskTracker.TodoList().AddReserved([]*TodoItem{reader})
}

func acceptedPhaseFixture(t *testing.T) (*Coordinator, *isolatedPhaseSnapshot, *phaseAcceptance) {
	t.Helper()
	c, g, _, _ := phaseWriterFixture(t, "true")
	ctx := t.Context()
	if err := c.SetAcceptance("test -f other"); err != nil {
		t.Fatal(err)
	}
	reader := g[1].item
	reader.Verify = "test -f other"
	reader.OccurrenceRevision = 2
	s, err := c.freezeIsolatedPhase(ctx, PhaseExecute, g)
	if err != nil {
		t.Fatal(err)
	}
	stagePublishWriter(t, c, s, g[0].item, "file", "first")
	stagePublishWriter(t, c, s, g[2].item, "other", "second")
	completePhaseReview(t, c, s, reader)
	for _, item := range c.taskTracker.TodoList().Items() {
		if _, err := c.appendTaskTransition(ctx, item, nil); err != nil {
			t.Fatal(err)
		}
	}
	r, err := c.verifyPhaseCandidate(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	return c, s, r
}

func reopenPhase(t *testing.T, c *Coordinator, run string) *Coordinator {
	t.Helper()
	if err := c.eventStore.Close(); err != nil {
		t.Fatal(err)
	}
	next := newTestCoordinator(t, withCoordinatorWorkspace(c.session.Workspace))
	next.session = c.session
	next.executionRunID = run
	next.projectDir = c.projectDir
	next.SetExecutionRegistry(c.ExecutionRegistry())
	next.acceptanceSpec, next.acceptanceContractRevision = c.teamAcceptanceContract()
	store, err := NewEventStore(next.session.Workspace, run, "session")
	if err != nil {
		t.Fatal(err)
	}
	next.eventStore = store
	t.Cleanup(func() { _ = store.Close() })
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	next.taskTracker.TodoList().AddReserved(ReduceToTodoList(events))

	return next
}

func interruptPhase(t *testing.T, c *Coordinator, s *isolatedPhaseSnapshot, r *phaseAcceptance, at string) {
	t.Helper()
	crashAt(t, at)
	defer noCrash()
	err := c.publishPhaseCandidate(t.Context(), s, r)
	if !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("did not reach %s: %v", at, err)
	}
}

func TestIsolatedPhasePublishRecovery(t *testing.T) {
	for _, at := range []string{"phase:intent", "phase:between", "phase:applied", "phase:receipt", "phase:terminal"} {
		t.Run(at, func(t *testing.T) {
			ctx := t.Context()
			c, s, r := acceptedPhaseFixture(t)

			interruptPhase(t, c, s, r, at)
			original, err := c.eventStore.ReadEvents()
			if err != nil || validateDerivedForkWorldSafety(original) == nil {
				t.Fatalf("pending fork: %v", err)
			}
			if _, err := c.freezeIsolatedPhase(ctx, s.phase, []isolatedPhaseMember{s.members["reader"]}); !errors.Is(err, errPhasePending) {
				t.Fatalf("pending snapshot: %v", err)
			}
			initial := map[string]os.FileInfo{}
			for _, path := range []string{"file", "other"} {
				name := filepath.Join(s.subject, path)
				if data, err := os.ReadFile(name); err == nil && string(data) != "base" {
					initial[path], _ = os.Stat(name)
				}
			}
			for n := 1; n <= 2; n++ {
				c = reopenPhase(t, c, fmt.Sprintf("restart-%d", n))
				if at == "phase:between" {
					if err := c.admitWorkspaceVersion(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.reconcileAttemptWorlds(ctx); err != nil {
					t.Fatal(err)
				}
				if err := c.requirePhasePublication(ctx, c.taskTracker.TodoList().Items(), ""); err != nil {
					t.Fatal(err)
				}
				if digest, err := isolatedPhaseBaseline(ctx, s.subject); err != nil || digest != r.CandidateDigest {
					t.Fatalf("subject %s %v", digest, err)
				}
				for _, path := range []string{"file", "other"} {
					info, err := os.Stat(filepath.Join(s.subject, path))
					if err != nil || initial[path] != nil && !os.SameFile(initial[path], info) {
						t.Fatalf("repeated change to %s: %v", path, err)
					}
					initial[path] = info
				}
				events, err := c.eventStore.ReadEvents()
				if err != nil || !sameCanonicalEvidence(original, events[:len(original)]) || validateDerivedForkWorldSafety(events) != nil {
					t.Fatalf("original history changed or still pending: %v", err)
				}
				for _, kind := range []EventType{EventPhasePublished, EventPhasePublishIntent} {
					got, err := c.eventStore.QueryEvents(EventQuery{Types: []string{string(kind)}})
					if err != nil || len(got) != 1 {
						t.Fatalf("%s = %d, %v", kind, len(got), err)
					}
				}
				rows, err := readTaskJournalRecords(ctx, c.eventStore.store.DB())
				if err != nil {
					t.Fatal(err)
				}
				results := map[string]int{}
				for _, row := range rows {
					var rec journalRecord
					if err := json.Unmarshal(row, &rec); err != nil {
						t.Fatal(err)
					}
					if rec.Op == "result" && rec.TypedResult != nil {
						results[rec.TaskID]++
					}
				}
				for _, w := range r.Contributions {
					if results[w.TaskID] != 1 {
						t.Fatalf("terminal journal rows: %v", results)
					}
					if item := c.todoItemByID(w.TaskID); item.Status != TaskDone || item.ExecutionReceipt.RunID != w.RunID {
						t.Fatalf("writer not restored: %+v", item)
					}
				}
			}
		})
	}
}

func TestIsolatedPhasePublishRefusals(t *testing.T) {
	for _, kind := range []string{"forged", "cancelled", "drift", "external", "reverted", "missing", "branch", "lost marker", "stale marker"} {
		t.Run(kind, func(t *testing.T) {
			c, s, r := acceptedPhaseFixture(t)
			ctx := t.Context()
			switch kind {
			case "forged", "cancelled", "drift":
				if kind == "forged" {
					body, _ := json.Marshal(r)
					r = &phaseAcceptance{}
					if err := json.Unmarshal(body, r); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "cancelled" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				if kind == "drift" {
					writeFixtureFile(t, s.subject, "outside", "new")
				}
				if err := c.publishPhaseCandidate(ctx, s, r); err == nil {
					t.Fatal("rejected evidence published")
				}
				events, _ := c.eventStore.QueryEvents(EventQuery{Types: []string{string(EventPhasePublishIntent)}})
				if len(events) != 0 {
					t.Fatal("intent committed")
				}
				return
			}
			interruptPhase(t, c, s, r, "phase:between")
			if kind == "external" {
				writeFixtureFile(t, s.subject, "unrelated", "edited")
			}
			if kind == "lost marker" {
				if err := os.Remove(c.session.WorkspaceVersion.phaseBarrierPath()); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "stale marker" {
				v := c.session.WorkspaceVersion
				b, err := v.readPhaseBarrier()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(v.phaseBarrierPath(), []byte(fmt.Sprintf(`{"Intent":%q,"Started":0}`, b.Intent)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "reverted" || kind == "stale marker" {
				writeFixtureFile(t, s.subject, "file", "base")
			}
			if kind == "missing" {
				b, _ := c.session.WorkspaceVersion.readPhaseBarrier()
				events, _ := c.eventStore.ReadEvents()
				groups, _ := phasePublications(events)
				if err := os.Remove(filepath.Join(attemptWorldsDir(s.control), groups[b.Intent].World, attemptWorldDeltaFile)); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := isolatedPhaseBaseline(ctx, s.subject)
			c = reopenPhase(t, c, "other-run")
			if kind == "lost marker" {
				if err := c.admitWorkspaceVersion(ctx); !errors.Is(err, errPhasePending) {
					t.Fatalf("admitted partial root: %v", err)
				}
				if _, err := c.freezeIsolatedPhase(ctx, s.phase, []isolatedPhaseMember{s.members["reader"]}); !errors.Is(err, errPhasePending) {
					t.Fatalf("read partial root: %v", err)
				}
				snapshots, err := c.eventStore.QueryEvents(EventQuery{Types: []string{string(EventWorkspaceSnapshotCommitted)}})
				if err != nil || len(snapshots) != 0 {
					t.Fatal("checkpointed interrupted publication")
				}
				return
			}
			if kind == "branch" {
				c.eventStore.SetBranchID("other")
			}
			if err := c.reconcileAttemptWorlds(ctx); !errors.Is(err, versionstore.ErrWorkspaceRecoveryRequired) {
				t.Fatalf("expected recovery stop: %v", err)
			}
			if after, _ := isolatedPhaseBaseline(ctx, s.subject); before != after {
				t.Fatal("overwrote drift")
			}
			if kind != "branch" && c.todoItemByID("writer").Status != TaskBlocked {
				t.Fatal("unproven publication not blocked")
			}
			if c.session.WorkspaceVersion.checkPhaseBarrier() == nil {
				t.Fatal("lost barrier")
			}
		})
	}
}

func TestIsolatedPhasePublishReaderBarrier(t *testing.T) {
	ctx := t.Context()
	c, s, r := acceptedPhaseFixture(t)
	reader := s.members["reader"]
	reader.item = cloneTodoItem(reader.item)
	reader.item.DependsOn = nil
	snapshot := func() (*isolatedAttempt, error) {
		group, err := c.freezeIsolatedPhase(ctx, s.phase, []isolatedPhaseMember{reader})
		if err != nil {
			return nil, err
		}
		_, a, err := c.preparePhaseDispatch(ctx, group, reader.item.ID, 2)
		return a, err
	}
	old, err := snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer c.closeIsolatedAttempt(ctx, old, "old snapshot")
	paused, release := make(chan struct{}), make(chan struct{})
	workspaceVersionStageHook = func(stage string) error {
		if stage == "phase:between" {
			close(paused)
			<-release
		}
		return nil
	}
	defer noCrash()
	done := make(chan error, 1)
	go func() { done <- c.publishPhaseCandidate(ctx, s, r) }()
	select {
	case err := <-done:
		t.Fatalf("no mutation pause: %v", err)
	case <-paused:
	}
	_, readErr := snapshot()
	admissionErr := c.admitWorkspaceVersion(ctx)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(readErr, versionstore.ErrVersionOperationInProgress) || !errors.Is(admissionErr, versionstore.ErrVersionOperationInProgress) {
		t.Fatalf("read=%v admission=%v", readErr, admissionErr)
	}
	fresh, err := snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer c.closeIsolatedAttempt(ctx, fresh, "new snapshot")
	if old.prepared.isolated.baseline.digest() != s.baseline || fresh.prepared.isolated.baseline.digest() != r.CandidateDigest || readFixtureFile(t, old.prepared.Root, "file") != "base" || readFixtureFile(t, fresh.prepared.Root, "other") != "second" {
		t.Fatal("mixed snapshot")
	}
	input := acceptedGateInput()
	input.Evidence.RunID = c.executionRunID
	if err := input.Evidence.Seal(); err != nil {
		t.Fatal(err)
	}
	c.lastEvidenceManifest = input.Evidence
	if result := c.applyCompletionGate(ctx, input.Result, input.Acceptance); !result.GoalSatisfied {
		t.Fatal(result.Reason)
	}
	if err := c.SetAcceptance("false"); err != nil {
		t.Fatal(err)
	}
	if result := c.applyCompletionGate(ctx, input.Result, input.Acceptance); result.GoalSatisfied {
		t.Fatal("stale receipt accepted")
	}
}

func TestIsolatedPhaseRequiredLockDoesNotReplaceBarrier(t *testing.T) {
	c, s, r := acceptedPhaseFixture(t)
	v := &c.session.WorkspaceVersion
	lock, err := versionstore.TryLockProject(v.StateDir, versionstore.LockOwner{WorkspaceID: v.WorkspaceID})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	v.Mode = versionstore.ModeRequired
	v.HoldsProjectLock = true
	interruptPhase(t, c, s, r, "phase:intent")
	original, err := v.readPhaseBarrier()
	if err != nil {
		t.Fatal(err)
	}
	if err := (phaseBarrier{Intent: digestText("second")}).persist(*v); !errors.Is(err, os.ErrExist) {
		t.Fatalf("collision: %v", err)
	}
	if b, err := v.readPhaseBarrier(); err != nil || b != original {
		t.Fatal("overwrote first publisher")
	}
	workspaceVersionStageHook = func(stage string) error {
		if stage == "phase:between" {
			if err := c.admitWorkspaceVersion(t.Context()); !errors.Is(err, versionstore.ErrVersionOperationInProgress) {
				t.Fatalf("concurrent admission: %v", err)
			}
		}
		return nil
	}
	defer noCrash()
	if err := c.reconcileAttemptWorlds(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestIsolatedPhasePreservesConcurrentEdit(t *testing.T) {
	c, s, r := acceptedPhaseFixture(t)
	workspaceVersionStageHook = func(stage string) error {
		if stage == "phase:between" {
			writeFixtureFile(t, s.subject, "other", "external")
		}
		return nil
	}
	defer noCrash()
	if err := c.publishPhaseCandidate(t.Context(), s, r); !errors.Is(err, errContributionEvidence) {
		t.Fatal(err)
	}
	if readFixtureFile(t, s.subject, "other") != "external" || c.todoItemByID("writer").Status != TaskBlocked {
		t.Fatal("external edit lost or group not blocked")
	}
}

func TestIsolatedPhaseRecoveryRefreshesProgress(t *testing.T) {
	c, s, r := acceptedPhaseFixture(t)
	var stale *EventStore
	workspaceVersionStageHook = func(stage string) error {
		switch stage {
		case "phase:intent":
			var err error
			stale, err = NewEventStore(s.control, "resume", "session")
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = stale.Close() })
		case "phase:between":
			return errSimulatedCrash
		}
		return nil
	}
	defer noCrash()
	if err := c.publishPhaseCandidate(t.Context(), s, r); !errors.Is(err, errSimulatedCrash) {
		t.Fatal(err)
	}
	noCrash()
	if err := c.eventStore.Close(); err != nil {
		t.Fatal(err)
	}
	c.eventStore = stale
	c.executionRunID = "resume"
	writeFixtureFile(t, s.subject, "file", "base")
	if err := c.reconcileAttemptWorlds(t.Context()); !errors.Is(err, errContributionEvidence) {
		t.Fatalf("reverted change accepted: %v", err)
	}
	if readFixtureFile(t, s.subject, "file") != "base" {
		t.Fatal("overwrote a reverted file")
	}
}
