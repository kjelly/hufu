package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const unstartedResumeTeam = `name: unstarted-team
worker-model: ollama/unstarted-fixture
coordinator-model: ollama/unstarted-fixture
result-transport: runtime
goal-mode: exploratory
timeout: 60
max-retries: 0
acceptance:
  required-workers: [worker]
  require-no-unresolved-tasks: true
workflow:
  phases: [prepare, verify]
policies:
  allow_phase_skip: true
delegation:
  bind-task-goal-contracts: true
contracts:
  - id: report
    agent: worker
    phase: prepare
    side_effect: none
    execution:
      requires_result: true
  - id: publish
    agent: worker
    phase: prepare
    depends-on-contracts: [report]
    side_effect: external_write
    recovery: manual
    execution:
      requires_result: true
  - id: check
    agent: worker
    phase: verify
    side_effect: none
    execution:
      requires_result: true
`

// TestResumeFirstRunsUnstartedManualTask interrupts the CLI inside a required
// batch. A manual external-write task that never began runs normally on resume,
// while one with a durable attempt start still needs a human.
func TestResumeFirstRunsUnstartedManualTask(t *testing.T) {
	for _, tc := range []struct {
		name       string
		killOn     string
		wantPublic int32
	}{
		{name: "never started", killOn: "ALPHA-GOAL", wantPublic: 1},
		{name: "started with unknown result", killOn: "BETA-GOAL", wantPublic: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			teamDir := filepath.Join(root, "teams", "unstarted-team")
			project := canonicalRuntimePath(filepath.Join(root, "project"))
			for _, dir := range []string{teamDir, project, filepath.Join(root, "home")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{
				"team.yaml":      unstartedResumeTeam,
				"worker.md":      "---\nname: worker\nrole: worker\n---\nReturn the requested report.\n",
				"coordinator.md": "---\nname: coordinator\nrole: coordinator\n---\nDispatch both contracts together, then finish.\n",
			}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(teamDir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var kill atomic.Bool
			var turns, betaRuns atomic.Int32
			var cmdProcess atomic.Pointer[os.Process]
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var request map[string]any
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				prompt := fmt.Sprint(request["messages"])
				if strings.Contains(fmt.Sprint(request["tools"]), "name:finish") {
					if turns.Add(1) == 1 {
						writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"worker","goal":"ALPHA-GOAL","contract_id":"report"},{"agent":"worker","goal":"BETA-GOAL","contract_id":"publish"}]}`)
						return
					}
					if turns.Load() == 2 {
						writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"worker","goal":"CHECK-GOAL","contract_id":"check"}]}`)
						return
					}
					writeResumeWorksetTurn(t, w, "finish", `{"response":"done","acknowledge_failed_tasks":true}`)
					return
				}
				if strings.Contains(prompt, "supplied model-authored claims schema") {
					writeResumeWorksetTurn(t, w, "", `{"status":"success","summary":"ok"}`)
					return
				}
				if kill.Load() && strings.Contains(prompt, tc.killOn) {
					if process := cmdProcess.Load(); process != nil {
						_ = process.Kill()
					}
					select {
					case <-r.Context().Done():
					case <-time.After(30 * time.Second):
					}
					return
				}
				if strings.Contains(prompt, "BETA-GOAL") {
					betaRuns.Add(1)
				}
				writeResumeWorksetTurn(t, w, "", "worker finished")
			}))
			t.Cleanup(server.Close)

			binary := buildTestBinary(t)
			workspace := filepath.Join(root, "workspace")
			run := func(subcommand string, args ...string) ([]byte, error) {
				launch := []string{subcommand, "--team", "unstarted-team", "--agent-team-search-path", filepath.Join(root, "teams"),
					"--workspace", workspace, "--provider-url", server.URL + "/v1", "--model", "ollama/unstarted-fixture",
					"--coordinator-model", "ollama/unstarted-fixture", "--context-window", "131072", "--timeout", "60", "--quiet"}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary, append(launch, args...)...)
				cmd.Dir = project
				cmd.Env = []string{"HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
					"HUFU_STATE_HOME=" + filepath.Join(root, "state"), "PATH=" + os.Getenv("PATH"),
					"TMPDIR=" + os.TempDir(), "GOMAXPROCS=2", "TERM=dumb", "NO_COLOR=1"}
				var combined bytes.Buffer
				cmd.Stdout, cmd.Stderr = &combined, &combined
				if err := cmd.Start(); err != nil {
					return nil, err
				}
				cmdProcess.Store(cmd.Process)
				err := cmd.Wait()
				return combined.Bytes(), err
			}
			kill.Store(true)
			output, err := run("run", "Publish after the report.")
			if err == nil {
				t.Fatalf("expected the interrupted run to fail: %s", output)
			}
			kill.Store(false)
			output, err = run("resume")
			if (err == nil) != (tc.wantPublic == 1) {
				t.Fatalf("resume error = %v, want success=%t\n%s", err, tc.wantPublic == 1, output)
			}
			needsHuman := strings.Contains(string(output), "requires manual intervention")
			if got := betaRuns.Load(); got != tc.wantPublic {
				t.Fatalf("publish ran %d times after resume, want %d\n%s", got, tc.wantPublic, output)
			}
			if needsHuman != (tc.wantPublic == 0) {
				t.Fatalf("manual intervention report = %t, want %t\n%s", needsHuman, tc.wantPublic == 0, output)
			}
		})
	}
}
