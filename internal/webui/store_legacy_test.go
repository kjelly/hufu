package webui

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func assertStartupRejected(t *testing.T, opts Options, message string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server, err := New(ctx, opts)
	if err == nil {
		cancel()
		_ = server.Wait()
		t.Fatalf("startup unexpectedly passed, want %q", message)
	}
	if !strings.Contains(err.Error(), message) {
		t.Fatalf("startup error = %v, want %q", err, message)
	}
}

func TestInterruptedJobBlocksOtherProjects(t *testing.T) {
	for _, source := range []string{"running", "cancelling", "interrupted", "legacy"} {
		t.Run(source, func(t *testing.T) {
			opts := testOptions(t)
			if source == "legacy" {
				writeLegacyHistory(t, opts, `[{"id":"old","team":"alpha","state":"running"}]`)
			} else {
				seedWebJobs(t, opts, Job{ID: firstJob, State: jobState(source)})
			}

			other := opts
			other.ProjectRoot = t.TempDir()
			other.Acknowledge = true
			assertStartupRejected(t, other, "another project")

			opts.Acknowledge = true
			_, stop := startTestServer(t, opts)
			stop()
			startTestServer(t, other)
		})
	}
}

func TestLegacyJobsMergeAndOnlyExplicitAcknowledgmentWritesHistory(t *testing.T) {
	opts := testOptions(t)
	const original = `[
		{"id":"11111111-1111-4111-8111-111111111111","team":"alpha","prompt":" old ","state":"running","unknown":{"count":12}},
		{"id":"22222222-2222-4222-8222-222222222222","team":"alpha","prompt":"duplicate","state":"finished"},
		{"id":"33333333-3333-4333-8333-333333333333","team":"alpha","prompt":"other","state":"failed"}
	]`
	path := writeLegacyHistory(t, opts, original)
	seedWebJobs(t, opts, Job{ID: secondJob, State: finished, Prompt: "SQLite copy"})
	server, stop := startTestServer(t, opts)
	jobs := readJobs(t, server)
	if got := len(jobs); got != 3 {
		t.Fatalf("merged history has %d jobs, want 3", got)
	}
	if jobs[0].ID != secondJob || jobs[0].Prompt != "SQLite copy" ||
		jobs[1].State != interrupted || jobs[1].Acknowledged || jobs[2].State != failed {
		t.Fatalf("incorrect legacy projection: %+v", jobs)
	}
	requireStatus(t, submitJob(t, server, firstJob, "old"), http.StatusAccepted)
	requireStatus(t, submitJob(t, server, firstJob, "different"), http.StatusConflict)
	requireStatus(t, submitJob(t, server, secondJob, "duplicate"), http.StatusConflict)
	requireStatus(t, submitJob(t, server, secondJob, "SQLite copy"), http.StatusAccepted)
	const newID = "44444444-4444-4444-8444-444444444444"
	requireStatus(t, submitJob(t, server, newID, "new"), http.StatusConflict)
	stop()
	if got := readHistoryBytes(t, path); !bytes.Equal(got, []byte(original)) {
		t.Fatal("reading and using legacy jobs changed their bytes")
	}

	opts.Acknowledge = true
	server, _ = startTestServer(t, opts)
	if job := awaitJob(t, server, firstJob, interrupted); !job.Acknowledged {
		t.Fatal("legacy interruption was not acknowledged")
	}
	requireStatus(t, submitJob(t, server, newID, "new"), http.StatusAccepted)

	var want, got []map[string]any
	if err := json.Unmarshal([]byte(original), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(readHistoryBytes(t, path), &got); err != nil {
		t.Fatal(err)
	}
	want[0]["state"] = "interrupted"
	wantBytes, err := json.Marshal(want, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := json.Marshal(got, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("legacy acknowledgment modified more than state: %s", gotBytes)
	}
}

func TestJobHistoryPrunesOnlyEligibleTerminalJobs(t *testing.T) {
	opts := testOptions(t)
	opts.Limits.MaxTerminalJobs = 2
	path := filepath.Join(opts.StateDir, "jobs.sqlite")
	const newest = "44444444-4444-4444-8444-444444444444"
	seedWebJobs(t, opts,
		Job{ID: firstJob, State: finished},
		Job{ID: secondJob, State: interrupted},
		Job{ID: thirdJob, State: queued},
		Job{ID: newest, State: finished},
	)
	server, _ := startTestServer(t, opts)
	jobs := readJobs(t, server)
	var ids []string
	for _, job := range jobs {
		ids = append(ids, job.ID)
	}
	if !slices.Equal(ids, []string{newest, thirdJob, secondJob}) {
		t.Fatalf("retained jobs newest-first = %v", ids)
	}
	for path, mode := range map[string]os.FileMode{opts.StateDir: 0o700, path: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("%s permissions = %o, want %o", filepath.Base(path), info.Mode().Perm(), mode)
		}
	}
}

func writeLegacyHistory(t *testing.T, opts Options, data string) string {
	t.Helper()
	path := filepath.Join(opts.StateDir, webProjectHash(opts.ProjectRoot)+".json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readHistoryBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
