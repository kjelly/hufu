package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/workspace/versionstore"
)

func TestBindResumePreflightVersionRequiresManagedWorkspace(t *testing.T) {
	for _, name := range []string{"managed", "unregistered", "missing_registry"} {
		t.Run(name, func(t *testing.T) {
			f := newVersionedCLIFixture(t)
			t.Chdir(f.subject)
			workspace := f.control
			if name == "unregistered" {
				workspace = t.TempDir()
			}
			if name == "missing_registry" {
				t.Setenv("HUFU_STATE_HOME", filepath.Join(t.TempDir(), "absent"))
			}
			session := &team.TeamSession{Workspace: workspace}
			before := session.WorkspaceVersion
			err := bindResumePreflightVersion(t.Context(), session)
			if name != "managed" {
				if !errors.Is(err, versionstore.ErrVersionedWorkspaceUnresolved) || !reflect.DeepEqual(before, session.WorkspaceVersion) {
					t.Fatalf("missing registry admitted or changed version binding: version=%+v error=%v", session.WorkspaceVersion, err)
				}
				if name == "missing_registry" {
					if _, err := os.Stat(os.Getenv("HUFU_STATE_HOME")); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("preflight created a missing registry")
					}
				}
				return
			}
			version := session.WorkspaceVersion
			if err != nil || version.ControlRoot != workspace || version.SubjectRoot != f.subject || version.WorkspaceID == "" || version.Mode == "" || version.HoldsProjectLock {
				t.Fatalf("managed preflight lost its read-only binding: version=%+v error=%v", version, err)
			}
		})
	}
}

// --repair-result reaches the runtime only for a task the runtime can assess.
// A cancelled schema correction with its rejected submission is such a task;
// a cancelled task without one is not.
func TestValidateResumeRepairTargetAdmitsCancelledResultRepair(t *testing.T) {
	cancelled := func(candidate *team.ResultCandidate) *team.TodoItem {
		return &team.TodoItem{
			ID: "5", Status: team.TaskError, FailureEvent: &team.FailureEventPayload{FailureClass: team.FailureCancelled}, ResultCandidate: candidate,
			ExecutionReceipt: &team.ExecutionReceipt{WorkSubmissionFailure: team.RepairFailureInvalidSchema, RepairProvenance: &team.RepairProvenance{Attempted: true}},
		}
	}
	for _, tc := range []struct {
		name     string
		item     *team.TodoItem
		admitted bool
	}{
		{name: "cancelled correction with its rejected submission", item: cancelled(&team.ResultCandidate{Version: 1}), admitted: true},
		{name: "cancelled task without a rejected submission", item: cancelled(nil)},
		{name: "blocked protocol task", item: &team.TodoItem{ID: "5", Status: team.TaskBlocked, FailureEvent: &team.FailureEventPayload{FailureClass: team.FailureProtocol}}, admitted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &team.ResumeSource{BranchID: "main", Session: &team.SessionData{Tasks: []*team.TodoItem{tc.item}}}
			if err := validateResumeRepairTarget(source, "5"); (err == nil) != tc.admitted {
				t.Fatalf("validateResumeRepairTarget = %v, want admitted=%v", err, tc.admitted)
			}
		})
	}
}
