package team

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kjelly/hufu/internal/tools"
)

func TestIsolatedPhaseDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, path, value       string
		reverse, remove, tamper bool
		want                    error
	}{
		{name: "different paths", path: "other", value: "second"},
		{name: "reverse completion", path: "other", value: "second", reverse: true},
		{name: "equivalent", path: "file", value: "first"},
		{name: "conflicting edits", path: "file", value: "second", want: &AttemptWorkspaceConflictError{}},
		{name: "delete and edit", path: "file", remove: true, want: &AttemptWorkspaceConflictError{}},
		{name: "world changed after staging", path: "other", value: "second", tamper: true, want: errContributionEvidence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, g, store, base := phaseWriterFixture(t, "check")
			s, err := c.freezeIsolatedPhase(ctx, PhaseExecute, g)
			if err != nil {
				t.Fatal(err)
			}
			writers := []isolatedPhaseMember{g[0], g[2]}
			if tc.reverse {
				writers[0], writers[1] = writers[1], writers[0]
			}
			for i, m := range writers {
				_, a, err := c.preparePhaseDispatch(ctx, s, m.item.ID, 1)
				if err != nil {
					t.Fatal(err)
				}
				w := a.prepared
				if got, err := os.ReadFile(filepath.Join(w.Root, "file")); err != nil || string(got) != "base" {
					t.Fatalf("writer saw %q %v", got, err)
				}
				if m.item.ID == "writer" {
					writeFixtureFile(t, w.Root, "file", "first")
				} else if tc.remove {
					if err := os.Remove(filepath.Join(w.Root, tc.path)); err != nil {
						t.Fatal(err)
					}
				} else {
					writeFixtureFile(t, w.Root, tc.path, tc.value)
				}
				delta, err := NewIsolatedCopyExecutionWorld().Delta(ctx, w)
				if err != nil {
					t.Fatal(err)
				}
				f := verifiedContributionFixture(t, c, m.item, delta)
				if i == 1 {
					if _, partial, err := c.preparePhaseDispatch(ctx, s, "reader", 1); partial != nil || !errors.Is(err, errPhaseIncomplete) {
						t.Fatalf("partial candidate: %v %v", partial, err)
					}
				}
				if _, err := c.stagePhaseDispatch(f.ctx, s, a); err != nil {
					t.Fatal(err)
				}
				c.closeIsolatedAttempt(ctx, a, "staged")
				if isLiveAttemptWorld(a.worldDir()) {
					t.Fatal("staged world still live")
				}
				if i == 1 && tc.tamper {
					writeFixtureFile(t, w.Root, "other", "changed")
				}
			}
			t.Cleanup(func() {
				if got, err := isolatedPhaseBaseline(context.Background(), s.subject); err != nil || got != base {
					t.Errorf("subject changed: %s %v", got, err)
				}
			})
			var digest string
			for attempt := 1; attempt <= 2; attempt++ {
				if attempt == 2 {
					if err := store.Close(); err != nil {
						t.Fatal(err)
					}
					// Every public invocation starts a new run, including a resume.
					restarted := newTestCoordinator(t, withCoordinatorWorkspace(c.session.Workspace))
					restarted.session = c.session
					restarted.projectDir = c.projectDir
					restarted.executionRunID = "run-resumed"
					restarted.SetExecutionRegistry(c.ExecutionRegistry())
					reopened, err := NewEventStore(c.session.Workspace, restarted.executionRunID, "session")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = reopened.Close() })
					restarted.eventStore = reopened
					for _, writer := range writers {
						restarted.taskTracker.TodoList().AddReserved([]*TodoItem{c.todoItemByID(writer.item.ID)})
					}
					c = restarted
					if err := c.reconcileAttemptWorlds(ctx); err != nil {
						t.Fatal(err)
					}
					s, err = c.freezeIsolatedPhase(ctx, PhaseExecute, g)
					if err != nil {
						t.Fatal(err)
					}
				}
				bound, a, err := c.preparePhaseDispatch(ctx, s, "reader", attempt)
				if tc.want != nil {
					var conflict *AttemptWorkspaceConflictError
					if a != nil || !(errors.Is(err, tc.want) || errors.As(tc.want, &conflict) && errors.As(err, &conflict)) {
						t.Fatalf("want %v, got %v %v", tc.want, a, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				w := a.prepared
				if bound.Value(tools.AgentReadOnlyExecutionKey) != true {
					t.Fatal("reader writable")
				}
				expected := attemptManifest{}
				for path, value := range map[string]string{"file": "first", tc.path: tc.value} {
					got, err := os.ReadFile(filepath.Join(w.Root, path))
					if err != nil || string(got) != value {
						t.Fatalf("%s: %q %v", path, got, err)
					}
					expected[path] = AttemptManifestEntry{Path: path, Kind: AttemptEntryFile, Mode: 0o644, SHA256: sha256HexBytes(got), Size: int64(len(got))}
				}
				scope := bound.Value(tools.AgentTaskPathScopeKey).(tools.AgentTaskPathScope)
				if scope.Digest != expected.digest() || attempt == 2 && digest != scope.Digest {
					t.Fatalf("candidate %s expected %s previous %s", scope.Digest, expected.digest(), digest)
				}
				digest = scope.Digest
				c.closeIsolatedAttempt(ctx, a, "reader finished")
			}
		})
	}
}

func phaseWriterFixture(t *testing.T, verify string) (*Coordinator, []isolatedPhaseMember, *EventStore, string) {
	t.Helper()
	ctx := t.Context()
	c, g := isolatedPhaseFixture(t)
	c.session.Workspace = c.session.Scope.ControlRoot
	c.projectDir = c.session.Scope.SubjectRoot
	store, err := NewEventStore(c.session.Workspace, c.executionRunID, "session")
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	t.Cleanup(func() { _ = store.Close() })
	base, err := isolatedPhaseBaseline(ctx, c.session.Scope.SubjectRoot)
	if err != nil {
		t.Fatal(err)
	}
	second := g[0]
	second.item = cloneTodoItem(second.item)
	second.item.ID = "second"
	g = append(g, second)
	g[1].item.DependsOn = []string{"writer"}
	for _, m := range g {
		item := m.item
		if item.SideEffect != SideEffectWorkspaceWrite {
			continue
		}
		item.Verify = verify
		item.RunInputSnapshotHash = "input"
		item.OccurrenceRevision = 2
		item.Status = TaskVerifying
		item.WorkItem, err = c.admittedWorkItemBinding(TaskDef{
			ContractID: item.ContractID, ContractHash: item.ContractHash,
			Verify: item.Verify, RunInputSnapshotHash: item.RunInputSnapshotHash,
			WorkItem: &WorkItemBinding{WorkItemID: item.ID, OwnershipMode: WorkItemOwnershipWriter, BaselineDigest: base},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	return c, g, store, base
}
