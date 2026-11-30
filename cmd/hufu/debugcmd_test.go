package main

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
)

func TestDebugCmd_WorkspaceValidation(t *testing.T) {
	tmpDir := t.TempDir()

	originalWD, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(originalWD)

	// 1. Create a fake workspace whose event store records a run
	workspaceDir := "workspace"
	writeEventJournal(t, workspaceDir, team.RunEvent{RunID: "run-12345", Type: "run_started", Payload: []byte(`{"team":"dev"}`)})

	// 2. Test missing run-id with an explicit compatibility workspace.
	cmd := newRootCommand()
	cmd.SetArgs([]string{"--workspace", workspaceDir, "debug", "run-missing"})
	err := cmd.Execute()
	if err == nil {
		t.Errorf("expected error for missing run-id, got nil")
	} else if !strings.Contains(err.Error(), "run ID \"run-missing\" not found") {
		t.Errorf("unexpected error message: %v", err)
	}

	// 3. Test existing run-id
	cmd = newRootCommand()
	cmd.SetArgs([]string{"--workspace", workspaceDir, "debug", "run-12345"})
	err = cmd.Execute()
	if err != nil {
		t.Errorf("expected success for existing run-id, got: %v", err)
	}

	bundlePath := filepath.Join(tmpDir, "hufu-debug-run-12345.tar.gz")
	if _, err := os.Stat(bundlePath); os.IsNotExist(err) {
		t.Errorf("expected bundle to be created at %s, but not found", bundlePath)
	}

	// 4. Test output collision
	cmd = newRootCommand()
	cmd.SetArgs([]string{"--workspace", workspaceDir, "debug", "run-12345"})
	err = cmd.Execute()
	if err == nil {
		t.Errorf("expected error when bundle already exists, got nil")
	} else if !strings.Contains(err.Error(), "refusing to overwrite existing bundle") {
		t.Errorf("unexpected error message for collision: %v", err)
	}
}

func TestDebugCmd_BundleContents(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Create a fake workspace with files
	workspaceDir := filepath.Join(tmpDir, "myworkspace")
	if err := os.MkdirAll(filepath.Join(workspaceDir, "logs", "task-output"), 0755); err != nil {
		t.Fatal(err)
	}

	writeEventJournal(t, workspaceDir, team.RunEvent{RunID: "run-bundle", Type: "run_started", Payload: []byte(`{"team":"dev"}`)})
	const sessionMarker = "session-checkpoint-marker"
	checkpoint := team.NewSession()
	checkpoint.AddEntry("user", sessionMarker)
	if err := team.SaveSession(workspaceDir, checkpoint); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", ".env"), []byte("API_TOKEN=top-secret-value"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "task-output", "transcript.txt"), []byte(`transcript`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspaceDir, "runtime", "artifacts"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "runtime", "artifacts", "binary-output"), []byte{0, 'P', 'R', 'I', 'V', 'A', 'T', 'E'}, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "runtime", "artifacts", "invalid-binary-output"), []byte{0xff, 0xfe, 0xfd, 'P', 'R', 'I', 'V', 'A', 'T', 'E'}, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "task-output", "format.log"), []byte("diagnostic-private-text\u200b"), 0644); err != nil {
		t.Fatal(err)
	}

	// 2. Test directory argument
	originalWD, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(originalWD)

	cmd := newRootCommand()
	cmd.SetArgs([]string{"debug", workspaceDir})
	err := cmd.Execute()
	if err != nil {
		t.Errorf("expected success for workspace dir, got: %v", err)
	}

	bundlePath := filepath.Join(tmpDir, "hufu-debug-myworkspace.tar.gz")
	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("failed to open bundle: %v", err)
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("failed to open gzip: %v", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	foundFiles := make(map[string]bool)
	var manifest []byte
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read error: %v", err)
		}
		foundFiles[hdr.Name] = true
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("failed to read bundle entry %s: %v", hdr.Name, err)
		}
		if hdr.Name == "bundle-manifest.json" {
			manifest = content
		}
		if strings.Contains(string(content), sessionMarker) {
			t.Fatalf("directory debug bundle included the session checkpoint in %s", hdr.Name)
		}
	}

	expectedFiles := []string{
		"logs/event_store.jsonl",
		"logs/task-output/transcript.txt",
		"bundle-manifest.json",
	}

	for _, ef := range expectedFiles {
		if !foundFiles[ef] {
			t.Errorf("expected bundle to contain %s, but it didn't", ef)
		}
	}
	if foundFiles["logs/.env"] {
		t.Fatal("directory debug bundle included a sensitive or non-run-scoped file")
	}
	for name := range foundFiles {
		if strings.Contains(name, runtimestore.File) {
			t.Fatalf("directory debug bundle copied the runtime database raw: %s", name)
		}
	}
	if !strings.Contains(string(manifest), "exported from runtime.sqlite") {
		t.Fatalf("manifest did not record the event journal export: %s", manifest)
	}
	if foundFiles["runtime/artifacts/binary-output"] {
		t.Fatal("directory debug bundle included binary content")
	}
	if foundFiles["runtime/artifacts/invalid-binary-output"] {
		t.Fatal("directory debug bundle included invalid UTF-8 binary content")
	}
	if !strings.Contains(string(manifest), "runtime/artifacts/binary-output") || !strings.Contains(string(manifest), "runtime/artifacts/invalid-binary-output") || !strings.Contains(string(manifest), "binary/unknown content") {
		t.Fatalf("manifest did not record binary omission: %s", manifest)
	}
	if foundFiles["logs/task-output/format.log"] || strings.Contains(string(manifest), "diagnostic-private-text") {
		t.Fatal("omission diagnostics exposed rejected file content")
	}
	for _, reason := range []string{"control character U+0000", "invalid UTF-8", "non-printable character U+200B"} {
		if !strings.Contains(string(manifest), reason) {
			t.Fatalf("manifest omitted rejection category %q", reason)
		}
	}
}

// TestDebugCmd_RedactsProviderTranscript is spec.md §36 Phase 7 PR-16's
// named test (TestDebugBundleRedactsProviderTranscript): a Codex provider
// transcript (internal/team/subagent_codex.go's codexTranscript.persist
// writes to logs/codex-transcripts/*.log) is troubleshooting-relevant
// evidence, not a credential file — it must be included in the debug
// bundle, but any secret-shaped content it happens to record (e.g. an
// api_key echoed into a milestone line) must still be redacted like any
// other included text file, through the same generic mechanism every other
// logs/ file already goes through.
func TestDebugCmd_RedactsProviderTranscript(t *testing.T) {
	tmpDir := t.TempDir()
	workspaceDir := filepath.Join(tmpDir, "myworkspace")
	transcriptDir := filepath.Join(workspaceDir, "logs", "codex-transcripts")
	if err := os.MkdirAll(transcriptDir, 0755); err != nil {
		t.Fatal(err)
	}
	const secretValue = "sk-super-secret-codex-value"
	transcriptContent := "2026-09-08T00:00:00Z attempt start task=1 attempt=1 model=gpt-5-codex\n" +
		"2026-09-08T00:00:01Z api_key: " + secretValue + "\n" +
		"2026-09-08T00:00:02Z turn completed turn_id=turn-1 status=success\n"
	if err := os.WriteFile(filepath.Join(transcriptDir, "1-attempt-1-123.log"), []byte(transcriptContent), 0644); err != nil {
		t.Fatal(err)
	}

	originalWD, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(originalWD)

	cmd := newRootCommand()
	cmd.SetArgs([]string{"debug", workspaceDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("expected success for workspace dir, got: %v", err)
	}

	bundlePath := filepath.Join(tmpDir, "hufu-debug-myworkspace.tar.gz")
	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("failed to open bundle: %v", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("failed to open gzip: %v", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	var transcriptData []byte
	found := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read error: %v", err)
		}
		if hdr.Name == "logs/codex-transcripts/1-attempt-1-123.log" {
			found = true
			transcriptData, err = io.ReadAll(tr)
			if err != nil {
				t.Fatalf("failed to read transcript entry: %v", err)
			}
		}
	}
	if !found {
		t.Fatal("debug bundle omitted the provider transcript entirely, want it included (redacted)")
	}
	if strings.Contains(string(transcriptData), secretValue) {
		t.Fatalf("debug bundle leaked the raw secret value in the provider transcript:\n%s", transcriptData)
	}
	if !strings.Contains(string(transcriptData), "[REDACTED]") {
		t.Fatalf("debug bundle transcript has no redaction marker, want the secret-shaped line redacted:\n%s", transcriptData)
	}
	if !strings.Contains(string(transcriptData), "turn completed turn_id=turn-1") {
		t.Fatalf("debug bundle transcript lost non-secret evidence it should have preserved:\n%s", transcriptData)
	}
}

func TestDebugCmd_RunIDContents(t *testing.T) {
	tmpDir := t.TempDir()

	workspaceDir := filepath.Join(tmpDir, "myworkspace")
	if err := os.MkdirAll(filepath.Join(workspaceDir, "logs", "task-output"), 0755); err != nil {
		t.Fatal(err)
	}
	writeEventJournal(t, workspaceDir,
		team.RunEvent{RunID: "run-42", Type: "run_started", Payload: []byte(`{"team":"dev"}`)},
		team.RunEvent{RunID: "run-42", TaskID: "task-7", Type: "task_started", Payload: []byte(`{"id":"task-7","attempt":1}`)},
		team.RunEvent{RunID: "run-42", TaskID: "task-7", Type: "task_blocked", Payload: []byte(`{"execution_receipt":{"tool_loop":{"trigger_call_id":"loop-trigger","reason":"repeated_success","threshold":3}}}`)},
	)
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "task-output", "task-7-run-42-attempt-1.jsonl"), []byte(`transcript attempt 1`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspaceDir, "logs", "artifacts", "meta"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspaceDir, "logs", "artifacts", "data"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "artifacts", "meta", "artifact-7.json"), []byte(`{"run_id":"run-42","name":"artifact"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "artifacts", "data", "artifact-7"), []byte("API_TOKEN=top-secret-value\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "artifacts", "meta", "artifact-invalid.json"), []byte(`{"run_id":"run-42","name":"invalid"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "artifacts", "data", "artifact-invalid"), []byte{0xff, 0xfe, 0xfd, 'S', 'E', 'C', 'R', 'E', 'T'}, 0644); err != nil {
		t.Fatal(err)
	}
	externalArtifact := filepath.Join(tmpDir, "outside-artifact.txt")
	if err := os.WriteFile(externalArtifact, []byte("outside-secret-value"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "logs", "artifacts", "meta", "artifact-link.json"), []byte(`{"run_id":"run-42","name":"linked"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalArtifact, filepath.Join(workspaceDir, "logs", "artifacts", "data", "artifact-link")); err != nil {
		t.Skipf("symlink test unavailable: %v", err)
	}

	originalWD, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(originalWD)

	cmd := newRootCommand()
	cmd.SetArgs([]string{"debug", "run-42", "-w", workspaceDir})
	err := cmd.Execute()
	if err != nil {
		t.Errorf("expected success for run-id, got: %v", err)
	}

	bundlePath := filepath.Join(tmpDir, "hufu-debug-run-42.tar.gz")
	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("failed to open bundle: %v", err)
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("failed to open gzip: %v", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	foundFiles := make(map[string]bool)
	var artifactData []byte
	var manifest []byte
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read error: %v", err)
		}
		foundFiles[hdr.Name] = true
		if hdr.Name == "logs/event_store.jsonl" {
			events, err := io.ReadAll(tr)
			if err != nil || !strings.Contains(string(events), `"trigger_call_id":"loop-trigger"`) {
				t.Fatalf("debug export lost the loop decision: %v", err)
			}
		}
		if hdr.Name == "logs/artifacts/data/artifact-7" {
			artifactData, err = io.ReadAll(tr)
			if err != nil {
				t.Fatalf("failed to read redacted artifact: %v", err)
			}
		}
		if hdr.Name == "bundle-manifest.json" {
			manifest, err = io.ReadAll(tr)
			if err != nil {
				t.Fatalf("failed to read bundle manifest: %v", err)
			}
		}
	}

	expectedFiles := []string{
		"logs/event_store.jsonl",
		"logs/execution-events.jsonl",
		"logs/task-output/task-7-run-42-attempt-1.jsonl",
		"bundle-manifest.json",
	}

	for _, ef := range expectedFiles {
		if !foundFiles[ef] {
			t.Errorf("expected bundle to contain %s, but it didn't", ef)
		}
	}
	if !foundFiles["logs/artifacts/data/artifact-7"] {
		t.Fatal("expected run-scoped artifact data in bundle")
	}
	if foundFiles["logs/artifacts/data/artifact-invalid"] || !strings.Contains(string(manifest), "logs/artifacts/data/artifact-invalid") || !strings.Contains(string(manifest), "binary/unknown content") {
		t.Fatalf("run-scoped invalid binary was not safely omitted: files=%v manifest=%s", foundFiles, manifest)
	}
	if strings.Contains(string(artifactData), "top-secret-value") || !strings.Contains(string(artifactData), "[REDACTED]") {
		t.Fatalf("run-scoped artifact was not redacted: %q", artifactData)
	}
	if foundFiles["logs/artifacts/data/artifact-link"] || strings.Contains(string(manifest), "outside-secret-value") || !strings.Contains(string(manifest), "logs/artifacts/data/artifact-link") || !strings.Contains(string(manifest), "symlink path") {
		t.Fatalf("run-scoped symlink was not safely omitted: files=%v manifest=%s", foundFiles, manifest)
	}
}

// TestDebugCmd_RejectsJSONLSymlinks covers both symlink boundaries: a
// runtime.sqlite that links outside the workspace is never opened, by run
// or directory export, and a filtered JSONL symlink is omitted.
func TestDebugCmd_RejectsJSONLSymlinks(t *testing.T) {
	tmpDir := t.TempDir()
	workspaceDir := filepath.Join(tmpDir, "workspace")
	logsDir := filepath.Join(workspaceDir, "logs")
	if err := os.MkdirAll(logsDir, 0755); err != nil {
		t.Fatal(err)
	}

	const outsideMarker = "outside-event-marker"
	externalWorkspace := filepath.Join(tmpDir, "external")
	writeEventJournal(t, externalWorkspace, team.RunEvent{RunID: "run-events-link", Type: "run_started", Payload: []byte(`{"note":"` + outsideMarker + `"}`)})
	if !strings.Contains(exportedEventLog(t, externalWorkspace), outsideMarker) {
		t.Fatal("external journal fixture does not carry the marker")
	}
	if err := os.Symlink(runtimestore.Path(externalWorkspace), runtimestore.Path(workspaceDir)); err != nil {
		t.Skipf("symlink test unavailable: %v", err)
	}

	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWD) }()

	cmd := newRootCommand()
	cmd.SetArgs([]string{"debug", "run-events-link", "-w", workspaceDir})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("event store symlink was not rejected: %v", err)
	}
	cmd = newRootCommand()
	cmd.SetArgs([]string{"debug", workspaceDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("directory export with a symlinked event store failed: %v", err)
	}
	bundle := readDebugBundle(t, filepath.Join(tmpDir, "hufu-debug-workspace.tar.gz"))
	for name, data := range bundle {
		if strings.Contains(string(data), outsideMarker) {
			t.Fatalf("directory bundle followed the event store symlink into %s", name)
		}
	}
	if manifest := string(bundle["bundle-manifest.json"]); !strings.Contains(manifest, "logs/event_store.jsonl") || !strings.Contains(manifest, "not a regular file") {
		t.Fatalf("symlinked event store was not reported as omitted: %s", manifest)
	}

	if err := os.Remove(runtimestore.Path(workspaceDir)); err != nil {
		t.Fatal(err)
	}
	writeEventJournal(t, workspaceDir, team.RunEvent{RunID: "run-filter", Type: "run_started", Payload: []byte(`{"team":"dev"}`)})
	externalJournal := filepath.Join(tmpDir, "external-task-journal.jsonl")
	if err := os.WriteFile(externalJournal, []byte(`{"run_id":"run-filter","task_id":"1","secret":"outside-secret"}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// The task journal lives in runtime.sqlite, so a stray file at its old
	// path, even a symlink out of the workspace, is never read.
	if err := os.Symlink(externalJournal, filepath.Join(logsDir, "task_journal.jsonl")); err != nil {
		t.Skipf("symlink test unavailable: %v", err)
	}

	cmd = newRootCommand()
	cmd.SetArgs([]string{"debug", "run-filter", "-w", workspaceDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("run-id export with a stray task journal symlink failed: %v", err)
	}
	runBundle := readDebugBundle(t, filepath.Join(tmpDir, "hufu-debug-run-filter.tar.gz"))
	for name, data := range runBundle {
		if strings.Contains(string(data), "outside-secret") {
			t.Fatalf("run-id bundle followed the stray task journal symlink into %s", name)
		}
	}
	if manifest := string(runBundle["bundle-manifest.json"]); !strings.Contains(manifest, "logs/task_journal.jsonl") {
		t.Fatalf("run-id bundle did not account for the task journal: %s", manifest)
	}
}

func TestDebugCmd_RejectsDanglingOutputSymlink(t *testing.T) {
	tmpDir := t.TempDir()
	workspaceDir := filepath.Join(tmpDir, "workspace")
	writeEventJournal(t, workspaceDir, team.RunEvent{RunID: "run-dangling", Type: "run_started", Payload: []byte(`{"team":"dev"}`)})

	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWD) }()

	// A dangling symlink at the bundle output path points outside the cwd.
	externalTarget := filepath.Join(tmpDir, "external-bundle-target.tar.gz")
	bundlePath := filepath.Join(tmpDir, "hufu-debug-run-dangling.tar.gz")
	if err := os.Symlink(externalTarget, bundlePath); err != nil {
		t.Skipf("symlink test unavailable: %v", err)
	}

	cmd := newRootCommand()
	cmd.SetArgs([]string{"debug", "run-dangling", "-w", workspaceDir})
	err = cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite existing bundle") {
		t.Fatalf("dangling output symlink was not rejected: %v", err)
	}

	// The external target must not have been created by following the symlink.
	if _, statErr := os.Stat(externalTarget); !os.IsNotExist(statErr) {
		t.Fatalf("debug command followed dangling output symlink and created external target: %v", statErr)
	}
}

func TestDebugCmd_ConcurrentOutputSwapDoesNotWriteExternal(t *testing.T) {
	tmpDir := t.TempDir()
	workspaceDir := filepath.Join(tmpDir, "workspace")
	writeEventJournal(t, workspaceDir, team.RunEvent{RunID: "run-swap", Type: "run_started", Payload: []byte(`{"team":"dev"}`)})

	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWD) }()

	// The external target is a real file with sentinel content. A concurrent
	// swap of the bundle path to a symlink pointing at it must never truncate
	// or overwrite it.
	externalTarget := filepath.Join(tmpDir, "external-swap-target.tar.gz")
	const sentinel = "EXTERNAL-SENTINEL-CONTENT"
	if err := os.WriteFile(externalTarget, []byte(sentinel), 0644); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(tmpDir, "hufu-debug-run-swap.tar.gz")

	stop := make(chan struct{})
	var swaps sync.WaitGroup
	swaps.Add(1)
	go func() {
		defer swaps.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Remove(bundlePath)
			if err := os.Symlink(externalTarget, bundlePath); err == nil {
				_ = os.Remove(bundlePath)
			}
		}
	}()

	cmd := newRootCommand()
	cmd.SetArgs([]string{"debug", "run-swap", "-w", workspaceDir})
	cmdErr := cmd.Execute()
	close(stop)
	swaps.Wait()

	// The command may succeed (creating its own regular file) or refuse to
	// overwrite, but it must never write through the symlink to the external
	// target.
	data, readErr := os.ReadFile(externalTarget)
	if readErr != nil {
		t.Fatalf("external target became unreadable: %v", readErr)
	}
	if string(data) != sentinel {
		t.Fatalf("concurrent output swap truncated/overwrote external target: %q", data)
	}
	if cmdErr != nil && !strings.Contains(cmdErr.Error(), "refusing to overwrite existing bundle") {
		t.Fatalf("unexpected error during concurrent output swap: %v", cmdErr)
	}
}

func TestDebugCmd_ConcurrentSymlinkSwapDoesNotLeak(t *testing.T) {
	tmpDir := t.TempDir()
	workspaceDir := filepath.Join(tmpDir, "workspace")
	dataDir := filepath.Join(workspaceDir, "logs", "artifacts", "data")
	metaDir := filepath.Join(workspaceDir, "logs", "artifacts", "meta")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(metaDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeEventJournal(t, workspaceDir, team.RunEvent{RunID: "run-race", Type: "run_started", Payload: []byte(`{"team":"dev"}`)})
	candidate := filepath.Join(dataDir, "race-artifact")
	backup := filepath.Join(dataDir, "race-artifact.safe")
	external := filepath.Join(tmpDir, "outside-secret.txt")
	if err := os.WriteFile(candidate, []byte("safe artifact"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(external, []byte("outside-race-secret"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "race-artifact.json"), []byte(`{"run_id":"run-race"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(dataDir, "race-artifact-link-probe")); err != nil {
		t.Skipf("symlink test unavailable: %v", err)
	}
	_ = os.Remove(filepath.Join(dataDir, "race-artifact-link-probe"))

	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWD) }()

	stop := make(chan struct{})
	var swaps sync.WaitGroup
	swaps.Add(1)
	go func() {
		defer swaps.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := os.Rename(candidate, backup); err != nil {
				continue
			}
			if err := os.Symlink(external, candidate); err == nil {
				_ = os.Remove(candidate)
			}
			_ = os.Rename(backup, candidate)
		}
	}()

	cmd := newRootCommand()
	cmd.SetArgs([]string{"debug", "run-race", "-w", workspaceDir})
	cmdErr := cmd.Execute()
	close(stop)
	swaps.Wait()
	if cmdErr != nil {
		t.Fatalf("concurrent debug export failed: %v", cmdErr)
	}

	f, err := os.Open(filepath.Join(tmpDir, "hufu-debug-run-race.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		data, readErr := io.ReadAll(tr)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(data), "outside-race-secret") {
			t.Fatalf("concurrent symlink swap leaked external content in %s", hdr.Name)
		}
	}
}

// readDebugBundle returns every entry of the debug bundle at path by name.
func readDebugBundle(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gr.Close()
	entries := make(map[string][]byte)
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[hdr.Name] = data
	}
}
