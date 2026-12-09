package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// trashedFixture creates one trashed workspace per team and returns the
// trash items sorted by trash ID, which is the order GC processes them.
func trashedFixture(t *testing.T, teams ...string) (*lifecycleFixture, []LifecycleItem) {
	t.Helper()
	return trashedFixtureWithHook(t, nil, teams...)
}

func trashedFixtureWithHook(t *testing.T, hook func(LifecycleStage) error, teams ...string) (*lifecycleFixture, []LifecycleItem) {
	t.Helper()
	fixture := newLifecycleFixture(t, hook)
	items := make([]LifecycleItem, 0, len(teams))
	for _, team := range teams {
		if _, err := fixture.manager.Resolve(t.Context(), ResolveRequest{StartDir: fixture.subjectRoot, TeamName: team, Mode: ResolveEnsure}); err != nil {
			t.Fatal(err)
		}
		deleted, err := fixture.manager.Delete(t.Context(), DeleteRequest{StartDir: fixture.subjectRoot, TeamName: team})
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, deleted.Items[0])
	}
	sort.Slice(items, func(i, j int) bool { return items[i].TrashID < items[j].TrashID })
	return fixture, items
}

func trashRecordExists(t *testing.T, fixture *lifecycleFixture, trashID string) bool {
	t.Helper()
	registry, err := OpenReadOnly(fixture.stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close() }()
	_, err = registry.GetTrashWorkspace(t.Context(), trashID)
	if err == nil {
		return true
	}
	if errors.Is(err, ErrNotFound) {
		return false
	}
	t.Fatal(err)
	return false
}

func TestWorkspaceGCMissingDirectoryDoesNotBlockLaterTrash(t *testing.T) {
	fixture, items := trashedFixture(t, "alpha", "beta", "gamma")
	if err := os.RemoveAll(items[0].TrashPath); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.manager.GC(t.Context(), GCRequest{Apply: true, TrashOlderThan: time.Nanosecond})
	if err != nil || result.Outcome != "complete" || len(result.Failures) != 0 || len(result.Purged) != len(items) {
		t.Fatalf("GC = %+v, %v", result, err)
	}
	for _, item := range items {
		if trashRecordExists(t, fixture, item.TrashID) || pathExists(item.TrashPath) {
			t.Fatalf("trash %s still present after GC", item.TrashID)
		}
	}
}

func TestWorkspaceGCReportsPartialAndFailedFailures(t *testing.T) {
	tests := []struct {
		name         string
		teams        []string
		corrupt      []int
		wantOutcome  string
		wantPurged   int
		wantFailures int
	}{
		{name: "one symlink among three is partial", teams: []string{"a", "b", "c"}, corrupt: []int{0}, wantOutcome: "partial", wantPurged: 2, wantFailures: 1},
		{name: "last candidate fails is partial", teams: []string{"a", "b"}, corrupt: []int{1}, wantOutcome: "partial", wantPurged: 1, wantFailures: 1},
		{name: "all fail is failed", teams: []string{"a", "b"}, corrupt: []int{0, 1}, wantOutcome: "failed", wantPurged: 0, wantFailures: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, items := trashedFixture(t, test.teams...)
			outside := t.TempDir()
			for _, index := range test.corrupt {
				if err := os.RemoveAll(items[index].TrashPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, items[index].TrashPath); err != nil {
					t.Fatal(err)
				}
			}
			result, err := fixture.manager.GC(t.Context(), GCRequest{Apply: true, TrashOlderThan: time.Nanosecond})
			if err == nil || result.Outcome != test.wantOutcome || len(result.Purged) != test.wantPurged || len(result.Failures) != test.wantFailures {
				t.Fatalf("GC = %+v, %v", result, err)
			}
			for position, index := range test.corrupt {
				failure := result.Failures[position]
				if failure.TrashID != items[index].TrashID || failure.Error == "" || !strings.Contains(err.Error(), failure.TrashID) {
					t.Fatalf("failure %d = %+v, error %v", position, failure, err)
				}
				if !trashRecordExists(t, fixture, items[index].TrashID) {
					t.Fatalf("rejected trash %s lost its registry record", items[index].TrashID)
				}
			}
			if !pathExists(outside) {
				t.Fatal("symlink target was deleted")
			}
		})
	}
}

func TestWorkspacePurgeMissingDirectoryRemovesOnlyRegistryRecord(t *testing.T) {
	fixture, items := trashedFixture(t, "alpha")
	if err := os.RemoveAll(items[0].TrashPath); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.manager.Purge(t.Context(), PurgeRequest{TrashID: items[0].TrashID})
	if err != nil || result.Outcome != "complete" || len(result.Items) != 1 {
		t.Fatalf("Purge = %+v, %v", result, err)
	}
	if trashRecordExists(t, fixture, items[0].TrashID) {
		t.Fatal("registry record survived purge of missing directory")
	}
}

func TestWorkspaceRestoreStillRejectsMissingTrashDirectory(t *testing.T) {
	fixture, items := trashedFixture(t, "alpha")
	if err := os.RemoveAll(filepath.Clean(items[0].TrashPath)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.Restore(t.Context(), RestoreRequest{TrashID: items[0].TrashID}); err == nil {
		t.Fatal("restore of missing trash directory succeeded")
	}
}

func TestWorkspaceGCInterruptedPurgeKeepsPartialOutcomeAndIsRepairable(t *testing.T) {
	tests := []struct {
		name  string
		stage LifecycleStage
	}{
		{name: "interrupted after reservation", stage: PurgeStageReserved},
		{name: "interrupted after directory removal", stage: PurgeStageRemoved},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			interrupt := true
			hook := func(stage LifecycleStage) error {
				if interrupt && stage == test.stage {
					return errors.New("crash")
				}
				return nil
			}
			fixture, items := trashedFixtureWithHook(t, hook, "alpha", "beta")
			result, err := fixture.manager.GC(t.Context(), GCRequest{Apply: true, TrashOlderThan: time.Nanosecond})
			if err == nil || result.Outcome != "partial" || len(result.Failures) != len(items) || len(result.Purged) != len(items) {
				t.Fatalf("GC = %+v, %v", result, err)
			}
			interrupt = false
			doctor, err := fixture.manager.Doctor(t.Context(), DoctorRequest{StartDir: fixture.subjectRoot, Repair: true})
			if err != nil || doctor.Outcome != "complete" {
				t.Fatalf("Doctor = %+v, %v", doctor, err)
			}
			for _, item := range items {
				if trashRecordExists(t, fixture, item.TrashID) || pathExists(item.TrashPath) {
					t.Fatalf("trash %s still present after doctor repair", item.TrashID)
				}
			}
		})
	}
}
