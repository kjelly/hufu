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
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/auditverify"
	"github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
	workspacepkg "github.com/kjelly/hufu/internal/workspace"
	"github.com/spf13/cobra"
)

func TestResumeVerifiedWorksetReportWithoutProvider(t *testing.T) {
	exerciseHufuPRResume(t, false)
}

func TestResumeHufuPRBeforePublication(t *testing.T) {
	exerciseHufuPRResume(t, true)
}

func exerciseHufuPRResume(t *testing.T, interruptBeforePublication bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("GitHub CLI fixture uses a POSIX shell")
	}
	search, err := filepath.Abs("../../.agent-teams")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	project := canonicalRuntimePath(filepath.Join(root, "project"))
	if output, err := exec.CommandContext(t.Context(), "git", "init", "--quiet", project).CombinedOutput(); err != nil {
		t.Fatalf("initialize project: %v\n%s", err, output)
	}
	logPath := filepath.Join(root, "github-calls")
	const githubFixture = `#!/bin/sh
printf '%s\n' "$*" >> "$HUFU_TEST_GITHUB_LOG"
case "$1 $2" in
  'pr view') printf '%s\n' '{"number":62,"url":"https://github.com/kjelly/hufu/pull/62","baseRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","headRefOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","changedFiles":1,"state":"MERGED","title":"Review fixture"}' ;;
  'api --hostname') printf '%s\n' '[[{"filename":"source.go","status":"added","additions":1,"patch":"@@ -0,0 +1 @@\n+// FixturePatchMarker"}]]' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "gh"), []byte(githubFixture), 0o700); err != nil {
		t.Fatal(err)
	}
	var offline, repeated atomic.Bool
	var providerCalls, coordinatorTurns atomic.Int32
	firstRun, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	assignedArtifact := regexp.MustCompile("`([^`]+)` \\(sha256 `[a-f0-9]{64}`\\)")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		if offline.Load() {
			t.Error("resume tried to contact the provider")
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request map[string]any
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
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
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Prepare discovery","contract_id":"prepare-discovery"}]}`)
			case 4:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Check integration requests","contract_id":"prepare-followup"}]}`)
			case 5:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Collect finding context","contract_id":"collect-finding-context"}]}`)
			case 6, 7:
				writeResumeWorksetTurn(t, w, "agent", fmt.Sprintf(`{"tasks":[{"agent":"reviewer","goal":"Check follow-up requests","contract_id":"collect-more-%d"}]}`, coordinatorTurns.Load()-5))
			case 8:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Finalize finding review","contract_id":"finish-finding-review"}]}`)
			case 9:
				if interruptBeforePublication && firstRun.Err() == nil {
					// The next coordinator turn starts after the report is saved.
					// Interrupt before returning a publication dispatch.
					coordinatorTurns.Add(-1)
					interrupt()
					return
				}
				if interruptBeforePublication && !repeated.Swap(true) {
					coordinatorTurns.Add(-1)
					writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Finalize again","contract_id":"finish-finding-review"}]}`)
					return
				}
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Handle optional publication","contract_id":"publish-pr-review"}]}`)
			case 10:
				writeResumeWorksetTurn(t, w, "agent", `{"tasks":[{"agent":"reviewer","goal":"Verify publication status","contract_id":"verify-pr-publication"}]}`)
			default:
				if interruptBeforePublication {
					writeResumeWorksetTurn(t, w, "finish", `{"response":"Review complete"}`)
					return
				}
				http.Error(w, "provider failed after verification", http.StatusBadRequest)
			}
		case strings.Contains(prompt, "FixturePatchMarker"):
			writeResumeWorksetTurn(t, w, "submit_result", `{"status":"success","summary":"Reviewed the fixture patch","structured_payload":{"context_status":"sufficient","requests":[],"report":"Offline verified review","findings":[],"limitations":[]}}`)
		default:
			if match := assignedArtifact.FindStringSubmatch(prompt); len(match) == 2 {
				writeResumeWorksetTurn(t, w, "view_artifact", fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, match[1]))
				return
			}
			t.Error("review worker received no assigned artifact")
			http.Error(w, "missing assigned artifact", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	workspace := filepath.Join(root, "workspace")
	binary := buildTestBinary(t)
	run := func(subcommand string, args ...string) ([]byte, error) {
		launch := []string{subcommand, "--team", "hufu-pr", "--agent-team-search-path", search,
			"--workspace", workspace, "--provider-url", server.URL + "/v1", "--model", "ollama/review-cli-fixture",
			"--coordinator-model", "ollama/review-cli-fixture", "--context-window", "131072", "--timeout", "120", "--quiet"}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, append(launch, args...)...)
		if subcommand == "run" {
			stop := context.AfterFunc(firstRun, cancel)
			defer stop()
		}
		cmd.Dir = project
		cmd.Env = []string{
			"HOME=" + filepath.Join(root, "home"),
			"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
			"HUFU_STATE_HOME=" + filepath.Join(root, "state"),
			"HUFU_TEST_GITHUB_LOG=" + logPath,
			"PATH=" + root + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TMPDIR=" + os.TempDir(), "GOMAXPROCS=2", "TERM=dumb", "NO_COLOR=1",
		}
		return cmd.CombinedOutput()
	}
	output, runErr := run("run", "--input", `pr.target={"action":"review","repository":"kjelly/hufu","number":62}`, "Review the fixture pull request.")
	if runErr == nil {
		t.Fatalf("expected interrupted delivery, got %q", output)
	}
	before, err := team.ReadResumeSource(workspace, "", "")
	if err != nil {
		t.Fatalf("read interrupted run (%v): %v\n%s", runErr, err, output)
	}
	if interruptBeforePublication {
		var reportSaved bool
		for _, item := range before.Session.Tasks {
			if item.ContractID == "publish-pr-review" {
				t.Fatal("publication was dispatched before the interruption")
			}
			reportSaved = reportSaved || item.ContractID == "finish-finding-review" && item.Status == team.TaskDone
		}
		if !reportSaved || before.Session.WorkflowState != team.PhaseExecute {
			t.Fatalf("expected a saved report before publication, phase=%s\n%s", before.Session.WorkflowState, output)
		}
	} else if before.Session.WorkflowState != team.PhaseDone || before.Session.RunResult == nil || before.Session.RunResult.GoalSatisfied {
		t.Fatalf("expected a verified workflow with pending delivery, phase=%s\n%s", before.Session.WorkflowState, output)
	}
	githubCalls, err := os.ReadFile(logPath)
	if err != nil || !bytes.Contains(githubCalls, []byte("/pulls/62/files")) {
		t.Fatalf("fixture did not fetch the review evidence: %q (%v)", githubCalls, err)
	}
	calls := providerCalls.Load()
	offline.Store(!interruptBeforePublication)
	if output, err := run("resume"); err != nil || !bytes.Contains(output, []byte("Offline verified review")) {
		t.Fatalf("CLI resume failed to deliver verified report: %v\n%s", err, output)
	}
	after, err := team.ReadResumeSource(workspace, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if interruptBeforePublication {
		assertResumedCloseout(t, before.Session.Tasks, after.Session.Tasks, repeated.Load())
	}
	result := after.Session.RunResult
	if result == nil || !result.GoalSatisfied || !strings.Contains(result.Response, "Offline verified review") {
		t.Fatal("resume did not deliver the verified workset report")
	}
	afterGitHub, err := os.ReadFile(logPath)
	if err != nil || !bytes.Equal(githubCalls, afterGitHub) {
		t.Fatalf("resume made unexpected GitHub calls: before=%q after=%q (%v)", githubCalls, afterGitHub, err)
	}
	if !interruptBeforePublication && providerCalls.Load() != calls {
		t.Fatal("report delivery contacted GitHub or the model provider")
	}
}

func writeResumeWorksetTurn(t *testing.T, w http.ResponseWriter, tool, value string) {
	t.Helper()
	delta := map[string]any{"role": "assistant", "content": value}
	finishReason := "stop"
	if tool != "" {
		delete(delta, "content")
		delta["tool_calls"] = []any{map[string]any{"index": 0, "id": "fixture-" + tool + value, "type": "function", "function": map[string]any{"name": tool, "arguments": value}}}
		finishReason = "tool_calls"
	}
	chunk := map[string]any{"id": "fixture", "object": "chat.completion.chunk", "created": 1, "model": "review-cli-fixture", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}}}
	body, err := json.Marshal(chunk)
	if err != nil {
		t.Error(err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", body)
}

func TestResumeRecoveryPreviewThenExecute(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: mise run test-integration")
	}
	for _, tc := range []struct {
		name                          string
		succeeds, delegated, noInputs bool
		workflow                      bool
	}{
		{name: "direct", succeeds: true},
		{name: "direct_exhausted"},
		{name: "delegated", succeeds: true, delegated: true},
		{name: "direct_empty_inputs", succeeds: true, noInputs: true},
		{name: "delegated_empty_inputs", succeeds: true, delegated: true, noInputs: true},
		{name: "failed_workflow", succeeds: true, delegated: true, workflow: true},
		{name: "failed_workflow_exhausted", delegated: true, workflow: true},
	} {
		t.Run(tc.name, func(t *testing.T) { exerciseResumeRecovery(t, tc.succeeds, tc.delegated, tc.noInputs, tc.workflow) })
	}
}

type resumeRecoveryFixtureOptions struct {
	versionedUpgrade bool
	upgradeContracts bool
	localRestoration bool
}

func TestResumeContractRecoveryUpgradesOnlyReturnedWork(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		t.Run(fmt.Sprintf("versioned=%t", versioned), func(t *testing.T) {
			exerciseResumeRecovery(t, true, true, true, true, resumeRecoveryFixtureOptions{upgradeContracts: true, versionedUpgrade: versioned})
		})
	}
}

func TestResumeRecoveryPreviewThenExecuteLocalResultAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: mise run test-integration")
	}
	t.Run("direct", func(t *testing.T) {
		exerciseResumeRecovery(t, false, false, false, false, resumeRecoveryFixtureOptions{localRestoration: true})
	})
	t.Run("failed_workflow", func(t *testing.T) {
		exerciseResumeRecovery(t, false, true, false, true, resumeRecoveryFixtureOptions{localRestoration: true})
	})
}

func exerciseResumeRecovery(t *testing.T, succeeds, delegated, noInputs, workflow bool, cases ...resumeRecoveryFixtureOptions) {
	t.Helper()
	var fixture resumeRecoveryFixtureOptions
	if len(cases) > 0 {
		fixture = cases[0]
	}
	upgradeContracts, versionedUpgrade, localRestoration := fixture.upgradeContracts, fixture.versionedUpgrade, fixture.localRestoration
	oldOpts := opts
	oldUpgrade, oldMetadata, oldRecoveryBranch, oldRecoveryPlan := resumeUpgradeContracts, resumeMetadataOnly, resumeRecoveryBranch, resumeRecoveryPlan
	t.Cleanup(func() {
		resumeUpgradeContracts, resumeMetadataOnly, resumeRecoveryBranch, resumeRecoveryPlan = oldUpgrade, oldMetadata, oldRecoveryBranch, oldRecoveryPlan
	})
	oldTeam, oldSearch, oldBranch, oldRun, oldTask, oldModel := resumeTeamName, resumeSearch, resumeBranch, resumeRun, resumeRepairResult, resumeRepairModel
	t.Cleanup(func() {
		opts = oldOpts
		resumeTeamName, resumeSearch, resumeBranch, resumeRun, resumeRepairResult, resumeRepairModel = oldTeam, oldSearch, oldBranch, oldRun, oldTask, oldModel
	})
	root := t.TempDir()
	search := filepath.Join(root, "teams")
	teamDir := filepath.Join(search, "fixture-team")
	for _, dir := range []string{teamDir, filepath.Join(root, "home"), filepath.Join(root, "project")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("HUFU_STATE_HOME", filepath.Join(root, "state"))
	t.Chdir(filepath.Join(root, "project"))
	// Recovery exercises durable CLI checkpoints and bounded collector turns;
	// its contract is turn/work preservation, not a five-second latency bound.
	files := map[string]string{
		"team.yaml":      "name: fixture-team\nworker-model: ollama/recovery-cli-fixture\ncoordinator-model: ollama/recovery-cli-fixture\nresult-transport: runtime\ngoal-mode: exploratory\ntimeout: 30\nmax-retries: 0\nacceptance:\n  required-workers: [worker]\n  require-no-unresolved-tasks: true\ninputs:\n  purpose:\n    type: string\n    default: review\n",
		"worker.md":      "---\nname: worker\nrole: worker\n---\nReturn a report with original limitations.\n",
		"coordinator.md": "---\nname: coordinator\nrole: coordinator\n---\nCall finish after recovery.\n",
	}
	if noInputs {
		files["team.yaml"], _, _ = strings.Cut(files["team.yaml"], "inputs:\n")
	}
	if workflow {
		files["team.yaml"] += "workflow:\n  phases: [prepare, verify]\npolicies:\n  allow_phase_skip: true\ndelegation:\n  bind-task-goal-contracts: true\ntasks:\n  - id: prepare\n    agent: worker\n    phase: prepare\n    side_effect: none\n    execution:\n      requires_result: true\n  - id: verify\n    agent: verifier\n    phase: verify\n    side_effect: none\n    execution:\n      requires_result: true\n"
		files["verifier.md"] = "---\nname: verifier\nrole: worker\n---\nVerify the retained result.\n"
	}
	if upgradeContracts {
		files["team.yaml"] = strings.ReplaceAll(files["team.yaml"], "execution:\n      requires_result: true", "result-contract: {schema: research.json, require-structured: true}\n    execution:\n      requires_result: true")
		files["team.yaml"] = strings.Replace(files["team.yaml"], "phase: prepare\n    side_effect: none", "phase: prepare\n    side_effect: browser_interaction\n    recovery: manual", 1)
		files["research.json"] = `{"type":"object","required":["findings"],"properties":{"findings":{"type":"array","maxItems":12,"items":{"type":"string"}}},"additionalProperties":false}`
	}
	if localRestoration {
		files["worker.md"] = strings.Replace(files["worker.md"], "role: worker\n", "role: worker\nresult-contract: {schema: restoration.json, require-structured: true}\n", 1)
		files["restoration.json"] = `{"type":"object","required":["rows","judgment"],"properties":{"rows":{"type":"array","items":{"type":"object","required":["id","requested"],"properties":{"id":{"type":"string"},"requested":{"type":"array","items":{"type":"string"}}}}},"judgment":{"type":"string"}}}`
		if workflow {
			files["team.yaml"] = strings.Replace(files["team.yaml"], "phase: prepare\n    side_effect: none", "phase: prepare\n    side_effect: none\n    result-contract: {schema: restoration.json, require-structured: true}", 1)
		}
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(teamDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var repair atomic.Bool
	var dispatched atomic.Bool
	var verificationDispatched atomic.Bool
	var workCalls, collectorCalls atomic.Int32
	var providerRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerRequests.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"model":"recovery-cli-fixture","parameters":"num_ctx 131072","model_info":{"general.architecture":"qwen2","qwen2.context_length":131072},"capabilities":["completion","tools"]}`)
			return
		}
		var request map[string]any
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
			return
		}
		prompt := fmt.Sprint(request["messages"])
		delta := map[string]any{"role": "assistant"}
		finishReason := "stop"
		if strings.Contains(prompt, "supplied model-authored claims schema") {
			turn := collectorCalls.Add(1)
			if localRestoration {
				if turn == 1 {
					delta["content"] = `{"status":"success","summary":"prior","structured_payload":{"rows":[{"id":"fixture","requested":[]}]}}`
				} else {
					delta["content"] = `{"status":"success","summary":"current","structured_payload":{"rows":[{"id":"fixture"}],"judgment":"original limitation"}}`
				}
			} else if upgradeContracts {
				findings := make([]string, 14)
				for i := range 14 {
					findings[i] = fmt.Sprint("Original finding ", i)
				}
				claims, _ := json.Marshal(map[string]any{"status": "success", "summary": "All original findings retained", "structured_payload": map[string]any{"findings": findings}})
				delta["content"] = string(claims)
			} else if repair.Load() && succeeds {
				delta["content"] = `{"status":"success","summary":"Original limitation preserved"}`
			} else {
				delta["content"] = `{"status":42,"summary":"Original limitation preserved"}`
			}
		} else if !repair.Load() && delegated && strings.Contains(fmt.Sprint(request["tools"]), "name:agent") && !dispatched.Swap(true) {
			finishReason = "tool_calls"
			arguments := `{"tasks":[{"agent":"worker","goal":"review fixture"}]}`
			if workflow {
				arguments = `{"tasks":[{"agent":"worker","goal":"review fixture","contract_id":"prepare"}]}`
			}
			delta["tool_calls"] = []any{map[string]any{"index": 0, "id": "fixture-delegate", "type": "function", "function": map[string]any{"name": "agent", "arguments": arguments}}}
		} else if repair.Load() && workflow && strings.Contains(fmt.Sprint(request["tools"]), "name:agent") && !verificationDispatched.Swap(true) {
			finishReason = "tool_calls"
			delta["tool_calls"] = []any{map[string]any{"index": 0, "id": "fixture-verify", "type": "function", "function": map[string]any{"name": "agent", "arguments": `{"tasks":[{"agent":"verifier","goal":"verify retained result","contract_id":"verify"}]}`}}}
		} else if (repair.Load() && !workflow) || (delegated && strings.Contains(fmt.Sprint(request["tools"]), "name:finish")) {
			finishReason = "tool_calls"
			delta["tool_calls"] = []any{map[string]any{"index": 0, "id": "recovery-finish", "type": "function", "function": map[string]any{"name": "finish", "arguments": `{"response":"Recovered review complete"}`}}}
		} else {
			workCalls.Add(1)
			delta["content"] = "Original completed work with a local limitation"
		}
		chunk := map[string]any{"id": "fixture", "object": "chat.completion.chunk", "created": 1, "model": "recovery-cli-fixture", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}}}
		body, err := json.Marshal(chunk)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", body)
	}))
	t.Cleanup(server.Close)
	workspace := filepath.Join(root, "workspace")
	// Both initial loading and resume must use this fixture's subject. Process
	// CWD is ambient state and can change while in-process tools finish.
	project := canonicalRuntimePath(filepath.Join(root, "project"))
	// Stop subject-root discovery here, independent of Git markers in the
	// configured temporary root or its ancestors.
	if output, err := exec.CommandContext(t.Context(), "git", "init", "--quiet", project).CombinedOutput(); err != nil {
		t.Fatalf("initialize recovery project: %v\n%s", err, output)
	}
	if upgradeContracts {
		mode := "off"
		if versionedUpgrade {
			mode = "required"
		}
		configDir := filepath.Join(os.Getenv("HOME"), ".config", "hufu")
		if err := os.MkdirAll(configDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(configDir, "hufu.yaml"), []byte("workspace-versioning:\n  mode: "+mode+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		managedRegistry, err := workspacepkg.OpenReadWrite(os.Getenv("HUFU_STATE_HOME"))
		if err != nil {
			t.Fatal(err)
		}
		managedProject, err := managedRegistry.RegisterProject(t.Context(), project)
		if err != nil {
			_ = managedRegistry.Close()
			t.Fatal(err)
		}
		managed, err := managedRegistry.CreateWorkspace(t.Context(), managedProject.ID, "fixture-team")
		if closeErr := managedRegistry.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		workspace = managed.ControlRoot
	}
	opts = runOptions{workspace: workspace, workspaceMode: "exact", startDir: project, subjectRoot: project, canonicalRun: true, providerURL: server.URL + "/v1", contextWindowOverride: 131072, displayMode: "plain", eventFormat: "text", autoApprove: true, quietMode: true}
	opts.modelOverride, opts.maxTokensOverride, opts.temperatureOverride = "ollama/recovery-cli-fixture", "4096", "0.15"
	opts.timeoutOverride = 45
	registry := team.NewTeamRegistry([]string{search})
	if err := registry.Discover(); err != nil {
		t.Fatal(err)
	}
	var tc *teamContext
	var err error
	if upgradeContracts {
		binding, _, bindErr := resolveExistingExecutionWorkspace(t.Context(), "fixture-team", true)
		if bindErr != nil {
			t.Fatal(bindErr)
		}
		binding, _, bindErr = bindManagedResumeWorkspace(t.Context(), binding, "fixture-team", false)
		if bindErr != nil {
			t.Fatal(bindErr)
		}
		tc, err = loadTeamByNameWithWorkspaceBinding(t.Context(), "fixture-team", binding, registry, opts.providerURL, "", newPathConsent(), nil, nil, false, false)
	} else {
		tc, err = loadTeamByName(t.Context(), "fixture-team", registry, opts.providerURL, "", nil, nil, nil, false, false)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	if tc.session.Scope.SubjectRoot != project {
		t.Fatalf("initial subject root = %q, want %q", tc.session.Scope.SubjectRoot, project)
	}
	interruptedCorrection := succeeds && !upgradeContracts
	if interruptedCorrection {
		execResumeRecoveryFixtureSQL(t, workspace, `CREATE TRIGGER interrupt_correction_preparation BEFORE INSERT ON events
			WHEN NEW.type = 'task_context_manifest'
			AND json_extract(NEW.payload, '$.context_manifests[0].purpose') = 'result_collection'
			AND EXISTS (SELECT 1 FROM events AS checkpoint
				WHERE checkpoint.run_id = NEW.run_id AND checkpoint.task_id = NEW.task_id
				AND checkpoint.type = 'task_result_collection_checkpointed'
				AND json_extract(checkpoint.payload, '$.execution_receipt.result_collection.last_rejected_turn') = 1)
			BEGIN SELECT RAISE(ABORT, 'fixture interrupted before correction reservation'); END`)
	}
	var direct *team.DirectAgentResult
	var directErr error
	if delegated {
		_, directErr = tc.coordinator.Run(t.Context(), "review fixture")
	} else {
		direct, directErr = tc.coordinator.RunDirectAgent(t.Context(), "worker", "review fixture")
	}
	if directErr == nil && (direct == nil || direct.Error == nil) {
		t.Fatal("invalid collector claims unexpectedly accepted")
	}
	if interruptedCorrection {
		execResumeRecoveryFixtureSQL(t, workspace, `DROP TRIGGER interrupt_correction_preparation`)
	}
	var blocked *team.TodoItem
	for _, item := range tc.coordinator.TaskTracker().TodoList().Items() {
		if item.Status == team.TaskBlocked && item.ExecutionReceipt != nil && item.ExecutionReceipt.ResultCollection != nil {
			blocked = item
			break
		}
	}
	if blocked == nil {
		t.Fatalf("original run did not preserve blocked collection: direct=%+v err=%v tasks=%+v", direct, directErr, tc.coordinator.TaskTracker().TodoList().Items())
	}
	snapshot := tc.coordinator.RunInputSnapshot()
	if snapshot == nil || team.ValidateRunInputSnapshot(snapshot) != nil || (noInputs && len(snapshot.Inputs) != 0) {
		t.Fatalf("original invocation has no frozen input identity: %+v", snapshot)
	}
	checkpoint := blocked.ExecutionReceipt.ResultCollection
	if blocked.RunInputSnapshotID != snapshot.ID || blocked.RunInputSnapshotHash != snapshot.SnapshotHash || blocked.ExecutionReceipt.RunInputSnapshotID != snapshot.ID || blocked.ExecutionReceipt.RunInputSnapshotHash != snapshot.SnapshotHash || checkpoint.InputsID != snapshot.ID || checkpoint.InputsSHA256 != snapshot.SnapshotHash {
		t.Fatalf("task/receipt/checkpoint lost invocation inputs: %+v", blocked)
	}
	if saved := team.LoadSession(workspace); saved != nil && saved.RecoveryRequired {
		t.Fatalf("initial run finalization incomplete: %s; result=%+v direct=%+v err=%v", saved.RecoveryReason, tc.coordinator.LastRunResult(), direct, directErr)
	}
	if err := tc.Close(); err != nil {
		t.Fatal(err)
	}
	tree, err := team.LoadSessionTree(workspace)
	if err != nil {
		t.Fatal(err)
	}
	resumeTeamName, resumeSearch, resumeBranch, resumeRun, resumeRepairResult, resumeRepairModel = "fixture-team", search, tree.ActiveBranch, blocked.ExecutionReceipt.RunID, blocked.ID, ""
	if workflow {
		source, err := team.ReadResumeSource(workspace, resumeBranch, "")
		if err != nil || source.Session.WorkflowState != team.PhaseFailed {
			t.Fatalf("fixture did not persist a failed workflow: source=%+v error=%v", source, err)
		}
	}
	originalWork, originalTurns := blocked.ExecutionReceipt.ResultCollection.Work, blocked.ExecutionReceipt.ResultCollection.TurnsUsed
	// Resume is a new CLI invocation: no original model/generation/timeout
	// flags survive. Rehydrate them from the selected SQLite event lineage.
	opts.modelOverride, opts.maxTokensOverride, opts.temperatureOverride = "", "", ""
	opts.timeoutOverride, opts.contextWindowOverride = 0, 0
	if localRestoration {
		assertLocalResultRepairCLI(t, workspace, blocked, &providerRequests, workflow)
		return
	}
	if upgradeContracts {
		if err := os.WriteFile(filepath.Join(teamDir, "research.json"), []byte(`{"type":"object","required":["findings"],"properties":{"findings":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}`), 0o600); err != nil {
			t.Fatal(err)
		}
		resumeUpgradeContracts, resumeMetadataOnly = true, !versionedUpgrade
		opts.dryRun, opts.outputFormat = true, "json"
		upgradeCmd := &cobra.Command{Use: "resume"}
		upgradeCmd.SetContext(t.Context())
		var upgradeOutput bytes.Buffer
		upgradeCmd.SetOut(&upgradeOutput)
		before := runtimeStoreFiles(t, workspace)
		beforeCalls := collectorCalls.Load()
		if err := runResumeCommand(upgradeCmd, nil); err != nil {
			t.Fatal(err)
		}
		var plan team.ContractRecoveryPlan
		if err := json.Unmarshal(upgradeOutput.Bytes(), &plan); err != nil || plan.Repaired != 1 || plan.Retried != 0 {
			t.Fatalf("upgrade plan=%+v err=%v", plan, err)
		}
		if !reflect.DeepEqual(before, runtimeStoreFiles(t, workspace)) || collectorCalls.Load() != beforeCalls || workCalls.Load() != 1 {
			t.Fatal("upgrade preview changed state or called a model")
		}
		opts.dryRun = false
		resumeRecoveryBranch, resumeRecoveryPlan = "result-upgrade", plan.SHA256
		upgradeOutput.Reset()
		if err := runResumeCommand(upgradeCmd, nil); err != nil {
			t.Fatal(err)
		}
		var publication struct {
			Branch       string `json:"branch"`
			RepairResult string `json:"repair_result"`
		}
		if err := json.Unmarshal(upgradeOutput.Bytes(), &publication); err != nil || publication.RepairResult != blocked.ID {
			t.Fatal("publication lost result-only continuation", err)
		}
		parent, err := team.ReadResumeSource(workspace, resumeBranch, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range parent.Session.Tasks {
			if item.ID == blocked.ID && (item.Status != team.TaskBlocked || item.ExecutionReceipt.ResultCollection.Work != originalWork || item.ExecutionReceipt.ResultCollection.TurnsUsed != originalTurns) {
				t.Fatal("parent work changed")
			}
		}
		if collectorCalls.Load() != beforeCalls || workCalls.Load() != 1 {
			t.Fatal("publication called models or worker")
		}
		resumeBranch = publication.Branch
		resumeUpgradeContracts, resumeMetadataOnly = false, false
		resumeRecoveryBranch, resumeRecoveryPlan = "", ""
	}
	before := runtimeStoreFiles(t, workspace)
	beforeCalls := collectorCalls.Load()
	opts.dryRun, opts.outputFormat = true, "json"
	cmd := &cobra.Command{Use: "resume"}
	cmd.SetContext(t.Context())
	var output bytes.Buffer
	cmd.SetOut(&output)
	t.Chdir(project)
	if succeeds && !delegated && !noInputs && !workflow {
		opts.temperatureOverride = "0.8"
		if err := runResumeCommand(cmd, nil); err != nil {
			t.Fatal(err)
		}
		var rejected team.ResultCollectionRecoveryAssessment
		if err := json.Unmarshal(output.Bytes(), &rejected); err != nil || rejected.Disposition != team.RecoveryBlocked {
			t.Fatalf("changed launch override was not blocked: %+v %v", rejected, err)
		}
		if !reflect.DeepEqual(before, runtimeStoreFiles(t, workspace)) || beforeCalls != collectorCalls.Load() {
			t.Fatal("blocked launch override wrote state or invoked a model")
		}
		opts.temperatureOverride = ""
		output.Reset()
	}
	if err := runResumeCommand(cmd, nil); err != nil {
		t.Fatal(err)
	}
	var a team.ResultCollectionRecoveryAssessment
	if err := json.Unmarshal(output.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	expectedDisposition := team.RecoveryRepairClaims
	if upgradeContracts {
		expectedDisposition = team.RecoveryCommitLocal
	} else {
		remainingTurns := 1
		if !succeeds {
			expectedDisposition, remainingTurns = team.RecoveryBlocked, 0
		}
		if a.Checkpoint == nil || a.Checkpoint.LastRejectedTurn != 2-remainingTurns || a.TurnsUsed != 2-remainingTurns ||
			a.RemainingTurns != remainingTurns || a.AdditionalTurns != 0 ||
			!slices.ContainsFunc(a.Checks, func(check team.ResultCollectionRecoveryCheck) bool {
				return check.Code == "collection_schema_budget" && check.Passed == succeeds
			}) {
			t.Fatalf("preview did not enforce original correction budget: %+v", a)
		}
	}
	if a.Disposition != expectedDisposition || a.TaskID != blocked.ID {
		t.Fatalf("preview=%+v; subject=%q cwd=%q", a, project, currentWorkingDir())
	}
	if !reflect.DeepEqual(before, runtimeStoreFiles(t, workspace)) || beforeCalls != collectorCalls.Load() {
		t.Fatal("CLI preview wrote state or called model")
	}
	repair.Store(true)
	opts.dryRun, opts.outputFormat = false, ""
	t.Chdir(project)
	runErr := runResumeCommand(cmd, nil)
	if (runErr == nil) != succeeds {
		t.Fatalf("repair succeeds=%t error=%v", succeeds, runErr)
	}
	source, err := team.ReadResumeSource(workspace, resumeBranch, "")
	if err != nil {
		t.Fatal(err)
	}
	var done *team.TodoItem
	for _, item := range source.Session.Tasks {
		if item.ID == blocked.ID {
			done = item
		}
	}
	expectedStatus, additional := team.TaskDone, 1
	if upgradeContracts {
		additional = 0
	}
	if !succeeds {
		expectedStatus, additional = team.TaskBlocked, 0
	}
	expectedWork, expectedCollections := int32(1), beforeCalls+int32(additional)
	if workflow && succeeds {
		expectedWork++
		expectedCollections++
		if source.Session.WorkflowState != team.PhaseDone {
			t.Fatalf("repaired task did not settle the failed workflow: %s", source.Session.WorkflowState)
		}
	}
	if done == nil || done.Status != expectedStatus || done.ExecutionReceipt.ResultCollection.Work != originalWork || done.ExecutionReceipt.ResultCollection.TurnsUsed != originalTurns+additional || workCalls.Load() != expectedWork || collectorCalls.Load() != expectedCollections {
		t.Fatalf("done=%+v work=%d collector=%d", done, workCalls.Load(), collectorCalls.Load())
	}
	if upgradeContracts {
		if _, err := inspect.LoadHistoricalResults(t.Context(), inspect.HistoricalResultScope{Workspace: workspace, Team: "fixture-team", Branch: resumeBranch}); err != nil {
			t.Fatalf("recovered results cannot be read: %v", err)
		}
		if source.Session.RunResult == nil {
			t.Fatal("recovered workflow has no terminal result")
		}
		audit, err := auditverify.VerifyWorkspaceRun(t.Context(), workspace, source.Session.RunResult.RunID, auditverify.VerifyOptions{})
		if err != nil || audit.Verdict != auditverify.AuditVerdictPass {
			t.Fatalf("recovered workflow audit=%+v err=%v", audit, err)
		}
	}
	if !succeeds {
		beforeCalls = collectorCalls.Load()
		used := done.ExecutionReceipt.ResultCollection.TurnsUsed
		if used != done.ExecutionReceipt.ResultCollection.TurnLimit {
			t.Fatal("repair stopped before its bounded allowance was exhausted")
		}
		resumeRepairResult = ""
		if err := runResumeCommand(cmd, nil); err == nil {
			t.Fatal("ordinary resume accepted unresolved exhausted collection")
		}
		if collectorCalls.Load() != beforeCalls || workCalls.Load() != 1 {
			t.Fatal("ordinary resume implicitly renewed collection budget or replayed work")
		}
		after, err := team.ReadResumeSource(workspace, resumeBranch, "")
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(after.Session.Tasks, func(item *team.TodoItem) bool { return item.ID == blocked.ID })
		if index < 0 {
			t.Fatal("original blocked task is missing")
		}
		if previous := after.Session.Tasks[index]; previous.Status != team.TaskBlocked ||
			!reflect.DeepEqual(previous.ExecutionReceipt.ResultCollection, checkpoint) ||
			len(previous.ExecutionReceipt.RepairProvenance.OperatorGrants) != 0 {
			t.Fatal("exhausted resume changed the original collection or added a grant")
		}
	}
}

func assertLocalResultRepairCLI(t *testing.T, workspace string, blocked *team.TodoItem, providerRequests *atomic.Int32, workflow bool) {
	t.Helper()
	requests := providerRequests.Load()
	before := runtimeStoreFiles(t, workspace)
	cmd := &cobra.Command{Use: "resume"}
	cmd.SetContext(t.Context())
	var output bytes.Buffer
	cmd.SetOut(&output)
	preview := func() team.ResultCollectionRecoveryAssessment {
		t.Helper()
		opts.dryRun, opts.outputFormat = true, "json"
		output.Reset()
		if err := runResumeCommand(cmd, nil); err != nil {
			t.Fatal(err)
		}
		var plan team.ResultCollectionRecoveryAssessment
		if err := json.Unmarshal(output.Bytes(), &plan); err != nil || plan.Disposition != team.RecoveryCommitLocal ||
			plan.ArrayRestoration == nil || plan.TurnsUsed != 2 || plan.AdditionalTurns != 0 || plan.ContinuesWorkflow {
			t.Fatalf("preview=%+v err=%v", plan, err)
		}
		return plan
	}
	initial := preview()
	if !reflect.DeepEqual(before, runtimeStoreFiles(t, workspace)) || providerRequests.Load() != requests {
		t.Fatal("preview changed the workspace or called the provider")
	}
	execResumeRecoveryFixtureSQL(t, workspace, `CREATE TRIGGER interrupt_local_collection_commit BEFORE INSERT ON events
		WHEN NEW.type = 'task_result_collection_checkpointed'
		AND json_extract(NEW.payload, '$.execution_receipt.result_collection.state') = 'committed'
		BEGIN SELECT RAISE(ABORT, 'fixture interruption after durable grant'); END`)
	opts.dryRun, opts.outputFormat = false, ""
	if err := runResumeCommand(cmd, nil); err == nil {
		t.Fatal("interrupted local commit reported workflow success")
	}
	execResumeRecoveryFixtureSQL(t, workspace, "DROP TRIGGER interrupt_local_collection_commit")
	continued := preview()
	if !reflect.DeepEqual(initial.ArrayRestoration, continued.ArrayRestoration) {
		t.Fatal("retry lost the original prepared claims")
	}
	opts.dryRun, opts.outputFormat = false, ""
	if err := runResumeCommand(cmd, nil); err == nil {
		t.Fatal("local result commit reported overall workflow acceptance")
	}
	source, err := team.ReadResumeSource(workspace, resumeBranch, "")
	if err != nil {
		t.Fatal(err)
	}
	selected := slices.IndexFunc(source.Session.Tasks, func(item *team.TodoItem) bool { return item.ID == blocked.ID })
	if selected < 0 || providerRequests.Load() != requests {
		t.Fatalf("local recovery lost its selected task or contacted the provider, requests before=%d after=%d", requests, providerRequests.Load())
	}
	item := source.Session.Tasks[selected]
	cp, original := item.ExecutionReceipt.ResultCollection, blocked.ExecutionReceipt.ResultCollection
	if item.Status != team.TaskDone || item.TypedResult == nil || item.TypedResult.Summary != "current" ||
		source.Session.RunResult == nil || source.Session.RunResult.GoalSatisfied || len(item.ExecutionReceipt.RepairProvenance.OperatorGrants) != 1 ||
		cp.Work != original.Work || !reflect.DeepEqual(cp.Request, original.Request) || !reflect.DeepEqual(cp.Response, original.Response) ||
		cp.TurnsUsed != original.TurnsUsed || cp.TurnLimit != original.TurnLimit {
		t.Fatalf("local repair changed the work, budget, or acceptance: task=%+v result=%+v", item, source.Session.RunResult)
	}
	if workflow && source.Session.WorkflowState != team.PhaseFailed {
		t.Fatalf("local repair changed the failure phase: %s", source.Session.WorkflowState)
	}
}

func execResumeRecoveryFixtureSQL(t *testing.T, workspace, statement string) {
	t.Helper()
	store, err := runtimestore.Open(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.DB().ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
}
