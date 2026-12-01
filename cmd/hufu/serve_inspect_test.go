package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/webui"
	"github.com/kjelly/hufu/internal/workspace"
)

func TestInspectInvocation(t *testing.T) {
	near := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	far := near.Add(time.Hour)
	otherRun := `{"identity":"foreign","until":"2099-01-01T00:00:00Z"}`
	for _, tc := range []struct {
		name, invocation    string
		state               webui.InvocationState
		events              []team.RunEvent
		lease               bool
		cooldown            time.Time
		outcome, stopReason string
	}{
		{name: "lease busy", lease: true, state: webui.InvocationLeaseBusy},
		{name: "lease only", state: webui.InvocationNotFound, events: []team.RunEvent{
			webInspectEvent(team.EventRunStarted, "inv", "run", `{}`),
		}},
		{name: "missing journal", invocation: "request", state: webui.InvocationNotFound},
		{name: "unknown invocation", invocation: "unknown", state: webui.InvocationNotFound, events: []team.RunEvent{
			webInspectEvent(team.EventRunStarted, "inv", "run", `{}`),
		}},
		{name: "unfinished", invocation: "inv", state: webui.InvocationUnfinished, events: []team.RunEvent{
			webInspectEvent(team.EventRunStarted, "inv", "run", `{}`),
		}},
		{name: "last finished outcome", invocation: "inv", state: webui.InvocationFinished, outcome: "completed", events: []team.RunEvent{
			webInspectEvent(team.EventRunStarted, "inv", "run", `{}`),
			webInspectEvent(team.EventRunFinished, "inv", "run", `{"outcome":"partial","response":"stale"}`),
			webInspectEvent(team.EventRunFinished, "inv", "run", `{"outcome":"completed","response":"Authorization: Bearer bearer-secret"}`),
			webInspectEvent(team.EventRunFinished, "other", "run-other", `{"outcome":"failed"}`),
		}},
		{name: "greatest current deadline for run", invocation: "inv", state: webui.InvocationFinished,
			outcome: "partial", stopReason: "budget_exceeded", cooldown: far, events: []team.RunEvent{
				webInspectEvent(team.EventProviderQuotaCooldown, "other", "run-other", otherRun),
				webInspectCooldown("primary", far.Add(time.Hour)),
				webInspectCooldown("primary", near),
				webInspectCooldown("secondary", far),
				webInspectEvent(team.EventRunFinished, "inv", "run", `{"outcome":"partial","stop_reason":"budget_exceeded"}`),
			}},
		{name: "cleared deadline", invocation: "inv", state: webui.InvocationFinished, outcome: "partial", events: []team.RunEvent{
			webInspectCooldown("primary", far),
			webInspectCooldown("primary", time.Time{}),
			webInspectEvent(team.EventProviderQuotaCooldown, "other", "run-other", otherRun),
			webInspectEvent(team.EventRunFinished, "inv", "run", `{"outcome":"partial"}`),
		}},
		{name: "oversized response", invocation: "inv", state: webui.InvocationFinished, outcome: "completed", events: []team.RunEvent{
			webInspectEvent(team.EventRunFinished, "inv", "run", `{"outcome":"completed","response":"`+strings.Repeat("x", (64<<10)+1)+`"}`),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli, state, resolved := newWebInspectWorkspace(t)
			if len(tc.events) > 0 {
				store, err := team.OpenEventStore(resolved.ControlRoot)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				for _, event := range tc.events {
					if _, err := store.AppendPersisted(event); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.lease {
				lease, err := workspace.AcquireWorkspaceLocks(state, []string{resolved.WorkspaceID})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lease.Close() })
			}
			db := runtimestore.Path(resolved.ControlRoot)
			paths := []string{db, db + "-wal", db + "-shm"}
			before := make([]webInspectFile, 0, len(paths))
			for _, path := range paths {
				before = append(before, snapshotWebInspectFile(t, path))
			}
			got, err := cli.InspectInvocation(t.Context(), "review", tc.invocation)
			if err != nil || got.State != tc.state || got.Outcome != tc.outcome ||
				got.StopReason != tc.stopReason || !got.QuotaCooldownUntil.Equal(tc.cooldown) {
				t.Fatalf("InspectInvocation = %+v, %v", got, err)
			}
			if (got.State == webui.InvocationFinished || got.State == webui.InvocationUnfinished) &&
				(got.RunID != "run" || got.BranchID != "main") {
				t.Fatalf("invocation target = %+v", got)
			}
			switch tc.name {
			case "last finished outcome":
				if !strings.Contains(got.Result, "Authorization: Bearer") || strings.Contains(got.Result, "bearer-secret") {
					t.Fatalf("unexpected response redaction")
				}
			case "oversized response":
				if got.Result != "The saved response is available in History." {
					t.Fatal("oversized response was not replaced")
				}
			}
			for i, path := range paths {
				after := snapshotWebInspectFile(t, path)
				if after.present != before[i].present || !after.modTime.Equal(before[i].modTime) ||
					!bytes.Equal(after.data, before[i].data) {
					t.Errorf("inspection changed %s", path)
				}
			}
		})
	}
}

func TestInspectInvocationRejectsNewerRuntimeSchema(t *testing.T) {
	cli, _, resolved := newWebInspectWorkspace(t)
	db, err := runtimestore.Open(t.Context(), resolved.ControlRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(t.Context(), `INSERT INTO schema_migrations
(version, name, applied_at, checksum) VALUES (999, 'future', 1, 'future')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := cli.InspectInvocation(t.Context(), "review", "inv")
	if err == nil || got.State != "" || !strings.Contains(err.Error(), "version 999") {
		t.Fatalf("InspectInvocation = %+v, %v", got, err)
	}
}

func newWebInspectWorkspace(t *testing.T) (webCLI, string, workspace.Resolution) {
	t.Helper()
	state := t.TempDir()
	t.Setenv("HUFU_STATE_HOME", state)
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	manager, err := workspace.NewManager(state)
	if err != nil {
		t.Fatal(err)
	}
	res, err := manager.Resolve(t.Context(), workspace.ResolveRequest{
		StartDir: project, TeamName: "review", Mode: workspace.ResolveEnsure,
	})
	if err != nil {
		t.Fatal(err)
	}
	return webCLI{project: project}, state, res
}

func webInspectEvent(kind team.EventType, invocation, run, payload string) team.RunEvent {
	return team.RunEvent{
		Type: string(kind), InvocationID: invocation, RunID: run, BranchID: "main",
		Actor: "fixture", Payload: []byte(payload),
	}
}

func webInspectCooldown(identity string, until time.Time) team.RunEvent {
	return webInspectEvent(team.EventProviderQuotaCooldown, "inv", "run",
		`{"identity":"`+identity+`","until":"`+until.Format(time.RFC3339Nano)+`"}`)
}

type webInspectFile struct {
	data    []byte
	modTime time.Time
	present bool
}

func snapshotWebInspectFile(t *testing.T, path string) webInspectFile {
	t.Helper()
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return webInspectFile{}
	}
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return webInspectFile{data: data, modTime: info.ModTime(), present: true}
}
