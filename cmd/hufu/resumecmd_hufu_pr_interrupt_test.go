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
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/team"
)

// TestResumeHufuPRInterruptedBeforePublication stops the default read-only
// hufu-pr CLI right after report finalization is done and before the
// publication task has begun, then resumes the same workspace.
func TestResumeHufuPRInterruptedBeforePublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("GitHub CLI fixture uses a POSIX shell")
	}
	search, err := filepath.Abs("../../.agent-teams")
	if err != nil {
		t.Fatal(err)
	}
	const githubFixture = `#!/bin/sh
printf '%s\n' "$*" >> "$HUFU_TEST_GITHUB_LOG"
case "$1 $2" in
  'pr view') printf '%s\n' '{"number":62,"url":"https://github.com/kjelly/hufu/pull/62","baseRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","headRefOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","changedFiles":1,"state":"MERGED","title":"Review fixture"}' ;;
  'api --hostname') printf '%s\n' '[[{"filename":"source.go","status":"added","additions":1,"patch":"@@ -0,0 +1 @@\n+// FixturePatchMarker"}]]' ;;
  *) exit 1 ;;
esac
`
	const attempts = 8
	for attempt := 1; attempt <= attempts; attempt++ {
		if exerciseHufuPRInterruptedResume(t, search, githubFixture, time.Duration(attempt)*25*time.Millisecond) {
			return
		}
		t.Logf("attempt %d: the stop did not land with publication pending; retrying", attempt)
	}
	t.Fatalf("could not stop hufu-pr between report finalization and publication in %d attempts", attempts)
}

// exerciseHufuPRInterruptedResume reports false when the stop landed after
// publication was not left pending (already started, or never created), so
// the caller can retry with a different stop delay.
func exerciseHufuPRInterruptedResume(t *testing.T, search, githubFixture string, killDelay time.Duration) bool {
	t.Helper()
	root := t.TempDir()
	project := canonicalRuntimePath(filepath.Join(root, "project"))
	if output, err := exec.CommandContext(t.Context(), "git", "init", "--quiet", project).CombinedOutput(); err != nil {
		t.Fatalf("initialize project: %v\n%s", err, output)
	}
	logPath := filepath.Join(root, "github-calls")
	if err := os.WriteFile(filepath.Join(root, "gh"), []byte(githubFixture), 0o700); err != nil {
		t.Fatal(err)
	}
	var coordinatorTurns atomic.Int32
	var process atomic.Pointer[os.Process]
	assignedArtifact := regexp.MustCompile("`([^`]+)` \\(sha256 `[a-f0-9]{64}`\\)")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request map[string]any
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		prompt := fmt.Sprint(request["messages"])
		switch {
		case strings.Contains(prompt, `typed JSON value for input "pr.target-language"`):
			if request["stream"] == true {
				writeResumeWorksetTurn(t, w, "", `"en"`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"id":"language","object":"chat.completion","created":1,"model":"review-cli-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"\"en\""},"finish_reason":"stop"}]}`)
		case strings.Contains(fmt.Sprint(request["tools"]), "name:finish"):
			switch coordinatorTurns.Add(1) {
			case 1:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Fetch the frozen scope","contract_id":"fetch-pr"}]}`)
			case 2:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Review the assigned part","contract_id":"analyze-pr"}]}`)
			case 3:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Collect finding context","contract_id":"collect-finding-context","evidence_from":["1","2"]}]}`)
			case 4:
				time.AfterFunc(killDelay, func() {
					if p := process.Load(); p != nil {
						_ = p.Kill()
					}
				})
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Finalize finding review","contract_id":"finish-finding-review","evidence_from":["3"]},{"agent":"reviewer","goal":"Handle optional publication","contract_id":"publish-pr-review"}]}`)
			case 5:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Verify publication status","contract_id":"verify-pr-publication"}]}`)
			default:
				writeResumeWorksetTurn(t, w, "finish", `{"response":"Review complete"}`)
			}
		case strings.Contains(prompt, "FixturePatchMarker"):
			writeResumeWorksetTurn(t, w, "submit_result", `{"status":"success","summary":"Reviewed the fixture patch","structured_payload":{"report":"Offline verified review","findings":[],"limitations":[]}}`)
		default:
			if match := assignedArtifact.FindStringSubmatch(prompt); len(match) == 2 {
				writeResumeWorksetTurn(t, w, "view_artifact", fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, match[1]))
				return
			}
			http.Error(w, "missing assigned artifact", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	workspace := filepath.Join(root, "workspace")
	binary := buildTestBinary(t)
	command := func(ctx context.Context, subcommand string, args ...string) *exec.Cmd {
		launch := []string{subcommand, "--team", "hufu-pr", "--agent-team-search-path", search,
			"--workspace", workspace, "--provider-url", server.URL + "/v1", "--model", "ollama/review-cli-fixture",
			"--coordinator-model", "ollama/review-cli-fixture", "--context-window", "131072", "--timeout", "120", "--quiet"}
		cmd := exec.CommandContext(ctx, binary, append(launch, args...)...)
		cmd.Dir = project
		cmd.Env = []string{"HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
			"HUFU_STATE_HOME=" + filepath.Join(root, "state"), "HUFU_TEST_GITHUB_LOG=" + logPath,
			"PATH=" + root + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TMPDIR=" + os.TempDir(), "GOMAXPROCS=2", "TERM=dumb", "NO_COLOR=1"}
		return cmd
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	first := command(ctx, "run", "--input", `pr.target={"action":"review","repository":"kjelly/hufu","number":62}`, "Review the fixture pull request.")
	var firstOutput bytes.Buffer
	first.Stdout, first.Stderr = &firstOutput, &firstOutput
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	process.Store(first.Process)
	if err := first.Wait(); err == nil {
		t.Fatalf("run finished before the interruption\n%s", firstOutput.String())
	}
	source, err := team.ReadResumeSource(workspace, "", "")
	if err != nil {
		t.Logf("interrupted session unreadable: %v", err)
		return false
	}
	pending := false
	for _, item := range source.Session.Tasks {
		if item.ContractID == "publish-pr-review" {
			pending = item.Status == team.TaskPending
		}
	}
	if !pending {
		return false
	}
	githubBefore, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	resume := command(ctx, "resume")
	output, err := resume.CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("Offline verified review")) {
		t.Fatalf("ordinary resume failed to deliver the report: %v\n%s", err, output)
	}
	if bytes.Contains(output, []byte("requires manual intervention")) {
		t.Fatalf("resume stopped for manual intervention\n%s", output)
	}
	after, err := team.ReadResumeSource(workspace, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if result := after.Session.RunResult; result == nil || !result.GoalSatisfied {
		t.Fatalf("resume did not satisfy the goal\n%s", output)
	}
	publishDone := false
	for _, item := range after.Session.Tasks {
		publishDone = publishDone || item.ContractID == "publish-pr-review" && item.Status == team.TaskDone
	}
	if !publishDone {
		t.Fatal("publication task did not complete on resume")
	}
	githubAfter, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(githubAfter[len(githubBefore):])), "\n") {
		if line != "" && !strings.HasPrefix(line, "pr view") && !strings.Contains(line, "/pulls/62/files") {
			t.Fatalf("resume made an unexpected GitHub call: %q", line)
		}
	}
	if bytes.Contains(githubAfter, []byte("POST")) || bytes.Contains(githubAfter, []byte("pr review")) || bytes.Contains(githubAfter, []byte("reviews")) {
		t.Fatalf("read-only run wrote to GitHub:\n%s", githubAfter)
	}
	return true
}
