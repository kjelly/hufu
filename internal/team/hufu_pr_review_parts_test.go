package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"text/template"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

const (
	prDenseKey        = "kjelly/hufu#62/part-3/model-2"
	prPrimaryKey      = "kjelly/hufu#62/part-1/model-1"
	prSharedKey       = "kjelly/hufu#62/part-1/model-2"
	prSharedFinding   = "Finding on line 5"
	prDistinctFinding = "Different finding at the same location"
	prLateFinding     = "Late finding on the added lines"
	prLateLimit       = "No callers outside the PR diff were inspected."
	prPrimaryFinding  = "Independent defect in the first part"
	prPrimaryLimit    = "Generated source was outside this part."
	// GitHub omits this file's patch in every review scenario built from the
	// default fixture, so the reports and publications list it as missing.
	prMissingPatch     = "generated/missing.pb.go"
	prPublishedFinding = "Finding kept in the publication"
)

func TestHufuPRUnboundWorksetRejectsExternalReviewer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI and external launcher use a POSIX shell")
	}
	checkout, _ := fakePRLookupCheckout(t, nil)
	started := filepath.Join(t.TempDir(), "external-started")
	c := newPRReviewCoordinatorForModels(t, checkout, "http://127.0.0.1:1", 0, 0, nil, []string{}, func(session *TeamSession) {
		cfg := defaultExecutionPolicyCodexConfig()
		cfg.Command = []string{"sh", "-c", "touch -- \"$1\"", "fake-codex", started}
		session.Config.SubagentProviders = map[string]agent.SubagentProviderConfig{"codex": cfg}
		session.Agents["reviewer"].Generation.Model = "codex/gpt-5"
	})
	ctx, _ := startPRReviewTestRun(t, c)
	if output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "fetch-pr", Goal: "fetch"}}); err != nil {
		t.Fatalf("fetch: %v (%s)", err, output)
	}
	output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "analyze-pr", Goal: "review"}})
	if err == nil || !strings.Contains(err.Error(), "require a direct language-model execution target") {
		t.Fatalf("external reviewer admission = %v (%s)", err, output)
	}
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID == "analyze-pr" && item.WorksetBinding != nil {
			t.Fatal("external reviewer leaf was created before rejecting its backend")
		}
	}
	if _, err := os.Stat(started); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("external reviewer process marker: %v", err)
	}
}

func TestWorksetFinalReportRequiresTerminalCommit(t *testing.T) {
	c := completedCycleCoordinator(t)
	c.session.ResultContracts = map[string]*CompiledResultContract{
		"report": {finalReportWorkset: "review", finalReport: template.Must(template.New("report").Parse("report"))},
	}
	c.terminalLifecycleRunID = c.executionRunID
	c.terminalLifecycleCandidate = &RunResult{RunID: c.executionRunID, Outcome: RunOutcomeCompleted}
	c.terminalLifecycleState = terminalLifecycleRecoveryRequired
	if err := c.checkWorksetReportCommit(); !errors.Is(err, errTerminalPersistenceUnconfirmed) {
		t.Fatalf("unconfirmed report delivery returned %v", err)
	}
	c.terminalLifecycleState = terminalLifecycleCommitted
	if err := c.checkWorksetReportCommit(); err != nil {
		t.Fatalf("confirmed report delivery returned %v", err)
	}
}

func TestHufuPRReviewsBoundedPartsForEveryModel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	shard, partitioned := os.LookupEnv("HUFU_TEST_BOUNDED_PARTS_SHARD")
	validShards := []string{"0", "1", "2"}
	if partitioned && !slices.Contains(validShards, shard) {
		t.Fatalf("invalid bounded review lifecycle shard %q", shard)
	}
	// Distribute the expensive publication and resume cases across the CI
	// runners. A regular go test run still runs every case in the listed order.
	for _, scenario := range []struct{ name, shard string }{
		{"finish", "0"},
		{"source retry", "1"},
		{"source exhausted", "0"},
		{"verifier long reason", "2"},
		{"publish", "1"},
		{"create PR comment", "2"},
		{"update PR comment", "1"},
		{"oversized publication", "0"},
		{"lost publication visible", "1"},
		{"lost publication hidden", "2"},
		{"coordinator output exhaustion", "0"},
		{"provider outage and resume", "2"},
		{"worker output exhaustion", "2"},
		{"large unavailable inventory", "1"},
		{"localized readiness", "2"},
		{"explicit language readiness", "1"},
	} {
		if !slices.Contains(validShards, scenario.shard) {
			t.Fatalf("invalid shard %q for scenario %q", scenario.shard, scenario.name)
		}
		if partitioned && scenario.shard != shard {
			continue
		}
		t.Run(scenario.name, func(t *testing.T) {
			testHufuPRReviewParts(t, scenario.name)
		})
	}
}

// longVerifierReason is 704 characters, above the former 700-character limit.
var longVerifierReason = strings.Repeat("字", 704)

func testHufuPRReviewParts(t *testing.T, scenario string) {
	t.Helper()
	exhaustOnePart := scenario == "worker output exhaustion"
	providerOutage := scenario == "provider outage and resume"
	oversizedPublication := scenario == "oversized publication" || scenario == "lost publication visible"
	lostPublication, publicationVisibility := strings.CutPrefix(scenario, "lost publication ")
	commentMethod, commentEndpoint, publicationURL := prCommentDestination(scenario)
	publishComment := commentMethod != ""
	publish := scenario == "publish" || publishComment || oversizedPublication || publicationVisibility
	if !publishComment {
		publicationURL = prPublicationIssueURL
	}
	longReason := scenario == "verifier long reason"
	wantFailure := exhaustOnePart || providerOutage || publicationVisibility
	largeInventory := scenario == "large unavailable inventory"
	sourceRetry := scenario == "source retry"
	sourceExhausted := scenario == "source exhausted"
	explicitLanguage := scenario == "explicit language readiness"
	readiness := scenario == "localized readiness" || explicitLanguage
	const unavailablePathPrefix = "unavailable-marker-"
	const readinessReport = "已核對 GitHub 的合併訊號。"
	const inventoryReport = "已檢視分派的檔案清單。"
	const oversizedFinding = "GitHub publication must preserve this finding locally"
	checkout, logPath := fakePRLookupCheckout(t, nil)
	if publishComment {
		t.Setenv("PR_LOOKUP_STATE", "OPEN")
		if commentMethod == "PATCH" {
			t.Setenv("PR_LOOKUP_EXISTING_COMMENT", "yes")
		}
	}
	if publicationVisibility {
		t.Setenv("PR_LOOKUP_LOST_PUBLICATION", lostPublication)
	}
	// Three one-file parts keep every selected model reviewing every part while
	// bounding the durable session this offline lifecycle replays per scenario.
	// Each checkpoint re-marshals, redacts and reloads the whole task list, so a
	// larger fixture exceeded the CI race-shard package timeout.
	// The source and verifier fault scenarios reuse the two-file publication
	// shape: they assert fault handling, not the three-part finding merge.
	smallFixture := publish || sourceRetry || sourceExhausted || longReason
	fileCount := 3
	if smallFixture {
		fileCount = 2
	}
	const outputLimit = 32 << 10 // The fixture cannot deliver a report above this work size.
	switch {
	case sourceRetry:
		t.Setenv("PR_LOOKUP_SOURCE_FAILURES", "1")
	case sourceExhausted:
		t.Setenv("PR_LOOKUP_SOURCE_FAILURES", "1000")
	}
	var files []map[string]any
	for i := range fileCount {
		files = append(files, map[string]any{
			"filename": fmt.Sprintf("source-%d.go", i), "status": "added", "additions": 180,
			"patch": "@@ -0,0 +1,180 @@\n" + strings.Repeat("+// "+strings.Repeat("review code ", 8)+"\n", 180),
		})
	}
	files = append(files, map[string]any{"filename": prMissingPatch, "status": "modified", "additions": 4000})
	if oversizedPublication {
		files = nil
		for i := range fileCount {
			files = append(files, map[string]any{
				"filename": fmt.Sprintf("source-%d.go", i), "status": "added", "additions": 40,
				"patch": "@@ -0,0 +1,40 @@\n" + strings.Repeat("+// "+strings.Repeat("review code ", 8)+"\n", 40),
			})
			for j := range 65 {
				files = append(files, map[string]any{
					"filename": fmt.Sprintf("oversized-unavailable-%d-%03d-%s.bin", i, j, strings.Repeat("long-segment/", 25)),
					"status":   "modified",
				})
			}
		}
	}
	if largeInventory {
		// The complete inventory is receipt-owned. Keep every path out of the
		// model-facing prompts while the scope and report stay small enough to
		// be redacted at each checkpoint of this offline lifecycle.
		files = nil
		for i := range 96 {
			files = append(files, map[string]any{
				"filename": fmt.Sprintf("%s%03d-%s.bin", unavailablePathPrefix, i, strings.Repeat("long-subdirectory/", 4)),
				"status":   "modified",
			})
		}
	}
	raw, err := json.Marshal([][]map[string]any{files})
	if err != nil {
		t.Fatal(err)
	}
	pages := filepath.Join(t.TempDir(), "files.json")
	if err := os.WriteFile(pages, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PR_LOOKUP_CHANGED_FILES", fmt.Sprint(len(files)))
	t.Setenv("PR_LOOKUP_FILE_PAGES", pages)
	var wireCalls atomic.Int64
	var coordinatorCalls atomic.Int64
	var providerOffline atomic.Bool
	var coordRef atomic.Pointer[Coordinator]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wireCalls.Add(1)
		if providerOffline.Load() {
			t.Error("offline report delivery tried to contact the provider")
			http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request struct {
			Model    string          `json:"model"`
			Messages json.RawMessage `json:"messages"`
			Tools    json.RawMessage `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		messages := string(request.Messages)
		if largeInventory && strings.Contains(messages, unavailablePathPrefix) {
			t.Error("unavailable paths leaked into the coordinator or collector prompt")
		}
		if strings.Contains(string(request.Tools), `"name":"finish"`) {
			call := coordinatorCalls.Add(1)
			if strings.Contains(messages, prLateFinding) || strings.Contains(messages, prPrimaryFinding) {
				t.Error("accepted findings were sent back through the coordinator model")
			}
			hasFindings := func() bool {
				return scenario == "finish" || scenario == "coordinator output exhaustion" || publish || providerOutage || sourceRetry || sourceExhausted || longReason
			}
			agentTask := func(contract, goal string, evidence ...string) string {
				task := map[string]any{
					"agent": "reviewer", "goal": goal, "contract_id": contract,
				}
				if contract == "integrate-pr" {
					task["agent"] = "integrator"
				}
				if len(evidence) > 0 {
					task["evidence_from"] = evidence
				}
				payload, _ := json.Marshal(map[string]any{"tasks": []map[string]any{task}})
				return string(payload)
			}
			stage := call
			if call == 4 {
				writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("prepare-discovery", "Prepare discovery"), call)
				return
			}
			if call > 4 {
				stage--
				if !readiness && !largeInventory {
					if call == 5 {
						writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("integrate-pr", "Review interactions"), call)
						return
					}
					stage--
				}
				if stage == 4 {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("prepare-followup", "Check integration requests"), call)
					return
				}
				stage--
			}
			firstCheck := int64(5)
			if hasFindings() {
				firstCheck++
			}
			if stage == firstCheck || stage == firstCheck+1 {
				contract := fmt.Sprintf("collect-more-%d", stage-firstCheck+1)
				writePRCoordinatorTool(t, w, request.Model, "agent", agentTask(contract, "Check follow-up requests"), call)
				return
			}
			if stage > firstCheck+1 {
				stage -= 2
			}
			switch stage {
			case 1:
				writePRCoordinatorTool(t, w, request.Model, "finish", `{"response":"premature success"}`, call)
			case 2:
				if !strings.Contains(messages, "cannot finish") {
					t.Error("premature finish was not rejected before dispatch")
				}
				writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("fetch-pr", "Fetch the frozen scope"), call)
			case 3:
				writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("analyze-pr", "Review each assigned part"), call)
			case 4:
				writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("collect-finding-context", "Collect finding context"), call)
			case 5:
				if hasFindings() {
					payload, _ := json.Marshal(map[string]any{"tasks": []map[string]any{{
						"agent": "finding-verifier", "goal": "Verify review candidates", "contract_id": "verify-findings",
					}}})
					writePRCoordinatorTool(t, w, request.Model, "agent", string(payload), call)
				} else {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("finish-finding-review", "Finalize finding review"), call)
				}
			case 6:
				if hasFindings() {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("finish-finding-review", "Finalize finding review"), call)
				} else {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("publish-pr-review", "Handle optional publication"), call)
				}
			case 7:
				if hasFindings() {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("publish-pr-review", "Handle optional publication"), call)
				} else {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("verify-pr-publication", "Verify publication status"), call)
				}
			case 8:
				if publicationVisibility {
					http.Error(w, "fixture interrupted before publication verification", http.StatusBadRequest)
					return
				}
				if hasFindings() {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("verify-pr-publication", "Verify publication status"), call)
					return
				}
				if scenario == "finish" || publish || sourceRetry || sourceExhausted || longReason {
					writePRCoordinatorTool(t, w, request.Model, "finish", `{"response":"omitted all findings"}`, call)
				} else {
					writeNativeRepairStream(t, w, map[string]any{"content": "omitted all findings"}, "length", request.Model)
				}
			default:
				if publicationVisibility && stage == 9 {
					writePRCoordinatorTool(t, w, request.Model, "agent", agentTask("verify-pr-publication", "Reconcile publication status"), call)
					return
				}
				if providerOutage {
					http.Error(w, "fixture coordinator provider failed after verification", http.StatusBadRequest)
				} else if scenario == "finish" || publish || sourceRetry || sourceExhausted || longReason {
					writePRCoordinatorTool(t, w, request.Model, "finish", `{"response":"omitted all findings"}`, call)
				} else {
					writeNativeRepairStream(t, w, map[string]any{"content": "omitted all findings"}, "length", request.Model)
				}
			}
			return
		}
		http.Error(w, "unexpected auxiliary model request", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	// The dense accepted reports stay out of this smaller coordinator window.
	c := newPRReviewCoordinator(t, checkout, server.URL, 0, 38000, nil)
	coordRef.Store(c)
	if publish {
		c.SetRunInputAssignments(append(slices.Clone(c.runInputAssignments),
			RunInputAssignment{Name: "pr.publish-review", RawValue: []byte("true"), Source: RunInputSourceCLI}))
	}
	prompt := "Review kjelly/hufu#62"
	if largeInventory || readiness {
		action := "review"
		inputs := []RunInputAssignment{{Name: "pr.review-models", RawValue: []byte(`["ollama/primary","ollama/secondary"]`), Source: RunInputSourceCLI}}
		prompt = "請審查 kjelly/hufu#62"
		if readiness {
			action, inputs, prompt = "assess_readiness", nil, "請評估 kjelly/hufu#62 是否可以合併"
			target := `{"action":"assess_readiness","repository":"kjelly/hufu","number":62}`
			if explicitLanguage {
				target = `{"action":"assess_readiness","repository":"kjelly/hufu","number":62,"response_language":"zh-TW"}`
			}
			inputs = append(inputs, RunInputAssignment{
				Name: "pr.target", RawValue: []byte(target), Source: RunInputSourceCLI,
			})
		}
		c.SetRunInputAssignments(inputs)
		c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
			if request.InputName == "pr.target-language" {
				if explicitLanguage {
					t.Error("supplemental resolution ran despite an explicitly supplied report language")
					return json.RawMessage(`"Traditional Chinese"`), nil
				}
				if request.Prompt != prompt || !strings.Contains(request.Guidance, "BCP 47") {
					t.Error("language resolution did not use the original user request")
				}
				return json.RawMessage(`"zh-TW"`), nil
			}
			if readiness {
				t.Error("semantic target resolution replaced the explicit PR target")
			}
			return fmt.Appendf(nil, `{"action":%q,"repository":"kjelly/hufu","number":62}`, action), nil
		}))
	}
	const failedKey = "kjelly/hufu#62/part-2/model-2"
	detail := strings.Repeat("Added code has the same trigger and impact. ", 8)
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if call.ToolChoice != nil && *call.ToolChoice == fantasy.ToolChoiceNone {
			return reviewTurn("", reviewStep("", fantasy.FinishReasonLength)), nil
		}
		id, _ := ctx.Value(todoIDKey{}).(string)
		item := c.todoItemByID(id)
		if largeInventory && strings.Contains(item.Constraints, unavailablePathPrefix) {
			t.Error("the worker constraints contain the unbounded unavailable paths")
		}
		if largeInventory && strings.Contains(call.Prompt, unavailablePathPrefix) {
			t.Error("the initial worker prompt contains the unbounded unavailable paths")
		}
		binding := item.WorksetBinding
		view := c.gatePolicyTools([]fantasy.AgentTool{tools.NewArtifactViewTool(tools.WithArtifactOpener(c.openArtifactRef))})[0]
		const readSize = 16 << 10
		key := ""
		var artifactContents strings.Builder
		for inputIndex, ref := range binding.Inputs {
			if ref.Bytes > outputLimit || (exhaustOnePart && binding.ItemKey == failedKey) {
				return reviewTurn("", reviewStep("", fantasy.FinishReasonLength)), nil
			}
			for offset := int64(0); offset < ref.Bytes; offset += readSize {
				token := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":%d}`, ref.ID, offset, readSize)
				read, err := view.Run(ctx, fantasy.ToolCall{ID: fmt.Sprintf("%d-%d", inputIndex, offset), Name: "view_artifact", Input: token})
				if err != nil || read.IsError {
					return nil, fmt.Errorf("read PR artifact: %s (%v)", read.Content, err)
				}
				artifactContents.WriteString(read.Content)
				if transcript, _ := ctx.Value(taskTranscriptKey{}).(*taskTranscript); longReason && transcript != nil {
					// The runtime seals the reads a protocol repair must replay; the
					// scripted stream calls the tool directly, so record them here.
					callID := fmt.Sprintf("%d-%d", inputIndex, offset)
					if err := errors.Join(transcript.RecordToolCall(callID, "view_artifact", token), transcript.RecordToolResult(callID, "view_artifact", read.Content, false)); err != nil {
						return nil, fmt.Errorf("record required read: %w", err)
					}
				}
				for line := range strings.SplitSeq(read.Content, "\n") {
					if strings.HasPrefix(line, evidenceKeyPrefix) {
						key = strings.Fields(line)[0]
					}
				}
			}
		}
		if item.ContractID == "verify-findings" {
			var decisions []map[string]any
			for _, vref := range binding.Inputs {
				reader, err := c.openArtifactRef(ctx, vref.ID)
				if err != nil {
					return nil, err
				}
				var content struct {
					Candidate struct {
						ID      string `json:"id"`
						Finding struct {
							Path    string `json:"path"`
							Line    int    `json:"line"`
							Summary string `json:"summary"`
						} `json:"finding"`
					} `json:"candidate"`
					Excerpts []struct {
						Location struct {
							Path string `json:"path"`
						} `json:"location"`
						Gap string `json:"gap"`
					} `json:"excerpts"`
				}
				err = json.NewDecoder(reader).Decode(&content)
				_ = reader.Close()
				if err != nil {
					return nil, err
				}
				title := content.Candidate.Finding.Summary
				reason := "Verified in frozen source."
				trigger := "Trigger for " + content.Candidate.Finding.Summary
				impact := "Impact for " + content.Candidate.Finding.Summary
				if oversizedPublication {
					prefix := fmt.Sprintf("%s (%s:%d)", content.Candidate.Finding.Summary, content.Candidate.Finding.Path, content.Candidate.Finding.Line)
					title = prefix
					if pad := 196 - len(prefix); pad >= 7 {
						title = prefix + " " + strings.Repeat("detail ", pad/7)
					}
					reason = strings.Repeat("Verified trigger reaches impact. ", 18)
					trigger = strings.Repeat("Caller supplies large input. ", 16)
					impact = strings.Repeat("Body exceeds GitHub limit. ", 17)
				}
				decision := map[string]any{
					"id": content.Candidate.ID, "disposition": "actionable",
					"reason": reason, "title": title, "trigger": trigger, "impact": impact,
					"evidence": []string{vref.ID},
				}
				if sourceExhausted {
					// Without source evidence the verifier can only keep the candidate open.
					// Its reason is the diagnostic the frozen-source artifact recorded, not a fixture string.
					const diagnostic = "every allowed attempt to read the file at the frozen revision"
					if len(content.Excerpts) == 0 || !strings.Contains(content.Excerpts[0].Gap, diagnostic) || content.Excerpts[0].Location.Path != content.Candidate.Finding.Path {
						return nil, fmt.Errorf("finding context for %s lacks the source retry exhaustion gap: %+v", content.Candidate.ID, content.Excerpts)
					}
					decision = map[string]any{
						"id": content.Candidate.ID, "disposition": "inconclusive",
						"reason": content.Excerpts[0].Gap + " (" + content.Excerpts[0].Location.Path + ")", "evidence": []string{vref.ID},
					}
				}
				if longReason {
					// The 704-character shape that blocked issue #168.
					decision = map[string]any{
						"id": content.Candidate.ID, "disposition": "inconclusive",
						"reason": longVerifierReason, "evidence": []string{vref.ID},
					}
				}
				decisions = append(decisions, decision)
			}
			encoded, err := json.Marshal(map[string]any{
				"status": "success", "summary": "Verified assigned candidates",
				"structured_payload": map[string]any{"decisions": decisions},
			})
			if err != nil {
				return nil, err
			}
			submit := c.gatePolicyTools([]fantasy.AgentTool{&submitResultTool{coordinator: c, todoID: id}})[0]
			res, err := submit.Run(ctx, fantasy.ToolCall{ID: "submit-verify", Name: submitResultToolName, Input: string(encoded)})
			if err != nil || res.IsError {
				return nil, fmt.Errorf("submit verify result: %s (%v)", res.Content, err)
			}
			return reviewTurn("", reviewStep("", fantasy.FinishReasonToolCalls)), nil
		}
		if item.ContractID == "analyze-pr" && (binding.Inputs[0].Bytes > outputLimit || (exhaustOnePart && binding.ItemKey == failedKey)) {
			return reviewTurn("", reviewStep("", fantasy.FinishReasonLength)), nil
		}
		if largeInventory || readiness {
			data := artifactContents.String()
			if !strings.Contains(data, "Response language: zh-TW") || !strings.Contains(data, "Evidence gaps:") ||
				largeInventory && !strings.Contains(data, "Patch unavailable.") ||
				readiness && !strings.Contains(data, "Readiness from observed GitHub signals: blocked") {
				t.Error("bounded evidence is missing its language, gap notes or readiness")
			}
		}
		report := `{"status":"success","summary":"Reviewed the assigned source part","structured_payload":{"report":"Reviewed the assigned source part and found no actionable defect.","findings":[],"limitations":[]}}`
		if item.ContractID == "analyze-pr" {
			report = strings.Replace(report, `"report":`, `"context_status":"sufficient","requests":[],"report":`, 1)
		}
		zhLabels := map[string]string{
			"head": "審查版本", "base": "基礎版本", "old": "舊版", "source_paths": "來源路徑",
			"actionable": "值得修正的問題", "no_actionable": "未確認需要修正的問題。",
			"low_priority": "低優先觀察", "inconclusive": "證據不足的候選問題", "refuted": "已排除的候選問題",
			"limitations": "證據限制", "trigger": "觸發條件", "impact": "影響", "evidence": "驗證證據", "readiness": "GitHub 合併就緒判定",
		}
		switch {
		case item.ContractID == "integrate-pr":
			if !strings.Contains(artifactContents.String(), "@@ -0,0") || strings.Count(artifactContents.String(), `"pass":`) < fileCount {
				t.Error("missing discovery reports")
			}
		case largeInventory:
			rawPayload, _ := json.Marshal(map[string]any{
				"status": "success", "summary": "Reviewed the assigned source part",
				"structured_payload": map[string]any{
					"requests": []any{}, "context_status": "sufficient", "report": inventoryReport, "findings": []any{}, "limitations": []any{},
					"labels":     zhLabels,
					"gap_labels": map[string]string{"github_patch_gaps": "GitHub 省略或截斷修補檔"},
				},
			})
			report = string(rawPayload)
		case readiness:
			rawPayload, _ := json.Marshal(map[string]any{
				"status": "completed_with_gaps", "summary": "Reviewed the assigned source part",
				"structured_payload": map[string]any{
					"requests": []any{}, "context_status": "sufficient", "report": readinessReport, "findings": []any{}, "limitations": []map[string]string{{"kind": "other", "impact": "GitHub 的檢查和討論串資料不完整。"}},
					"labels":     zhLabels,
					"gap_labels": map[string]string{"thread_coverage": "審查討論串涵蓋不完整", "no_checks": "GitHub 未回傳檢查結果"},
				},
			})
			report = string(rawPayload)
		case smallFixture:
			path := "source-0.go"
			if strings.Contains(artifactContents.String(), "source-1.go") {
				path = "source-1.go"
			}
			firstLine := 22
			if item.ExecutionTarget.String() == "ollama/secondary" {
				firstLine = 30
			}
			report = prReviewResult(t, key, path, firstLine, 5, oversizedFinding, "Publication request used the complete review.", detail)
			if !oversizedPublication {
				// Two short findings per pass keep the publication within GitHub's body limit.
				report = prReviewResult(t, key, path, 5, 2, prPublishedFinding, prPrimaryLimit, "Added code has a defect.")
			}
		case binding.ItemKey == prDenseKey:
			report = prReviewResult(t, key, "source-2.go", 11, 8, prLateFinding, prLateLimit, detail)
		case binding.ItemKey == prPrimaryKey:
			report = prReviewResult(t, key, "source-0.go", 5, 8, prPrimaryFinding, prPrimaryLimit, detail)
		case binding.ItemKey == prSharedKey:
			report = prReviewResult(t, key, "source-0.go", 5, 2, prDistinctFinding, prPrimaryLimit, detail)
		}
		submit := c.gatePolicyTools([]fantasy.AgentTool{&submitResultTool{coordinator: c, todoID: id}})[0]
		result, err := submit.Run(ctx, fantasy.ToolCall{ID: "submit-pr", Name: submitResultToolName, Input: report})
		if err != nil || result.IsError {
			return nil, fmt.Errorf("submit PR result: %s (%v)", result.Content, err)
		}
		return reviewTurn("", reviewStep("", fantasy.FinishReasonToolCalls)), nil
	}})
	report, runErr := c.Run(t.Context(), prompt)
	if (runErr != nil) != wantFailure {
		t.Fatalf("unexpected review outcome after %d coordinator calls: %v (%.500q)", coordinatorCalls.Load(), runErr, report)
	}
	if wantFailure && (c.LastRunResult() == nil || c.LastRunResult().GoalSatisfied) {
		t.Fatalf("review unexpectedly reported success after interruption: %+v", c.LastRunResult())
	}
	if longReason {
		// The 704-character reason passes the contract, is stored whole, and the
		// review completes with the candidates reported as inconclusive.
		verified := 0
		for _, item := range c.taskTracker.TodoList().Items() {
			if item.ContractID != "verify-findings" {
				continue
			}
			result := c.GetTaskResult(item.ID)
			if item.Status != TaskDone || !isVerifySuccess(item.VerifyResult) || result == nil || result.StructuredPayload == nil ||
				!strings.Contains(string(result.StructuredPayload.Value), longVerifierReason) {
				t.Errorf("%s did not keep the complete reason: status=%s result=%+v", item.ID, item.Status, result)
				continue
			}
			verified++
		}
		if verified == 0 {
			t.Error("no verification task ran")
		}
		if !strings.Contains(report, "Inconclusive candidates:") ||
			!strings.Contains(report, "No actionable findings confirmed.") ||
			!strings.Contains(report, "hufu results report --team hufu-pr") ||
			strings.Contains(report, "<details>") ||
			strings.Contains(report, longVerifierReason) {
			t.Fatalf("default report did not summarize inconclusive candidates without listing details: %.500q", report)
		}
		events, err := readValidatedEventJournal(t.Context(), c.session.Workspace)
		if err != nil {
			t.Fatal(err)
		}
		runID := c.LastRunResult().RunID
		index := slices.IndexFunc(events, func(event RunEvent) bool {
			return event.Type == string(EventRunFinished) && event.RunID == runID
		})
		if index < 0 {
			t.Fatal("missing terminal event for long-reason review")
		}
		saved, err := LoadRunReport(t.Context(), c.session.Workspace, events[index].ID)
		if err != nil {
			t.Fatal(err)
		}
		detailIdx := slices.IndexFunc(saved.Sections, func(section RunReportSection) bool {
			return section.ID == "review-detail"
		})
		if detailIdx < 0 || !strings.Contains(saved.Sections[detailIdx].Markdown, "### Inconclusive candidates") ||
			!strings.Contains(saved.Sections[detailIdx].Markdown, longVerifierReason[:100]) {
			t.Fatalf("saved detail report section missing inconclusive record: %+v", saved.Sections)
		}
		return
	}
	parts := map[string][]string{}
	children := map[string]string{}
	evidence := map[string]string{}
	var receipt *WorksetExpansionReceipt
	var verifiedParts []*TodoItem
	for _, item := range c.taskTracker.TodoList().Items() {
		if (largeInventory || readiness) && item.ContractID == "fetch-pr" {
			output, err := json.Marshal(item.TypedResult.RuntimeOutputs["scope"])
			if err != nil || (largeInventory && strings.Count(string(output), unavailablePathPrefix) != len(files)) ||
				!strings.Contains(string(output), `"response_language":"zh-TW"`) {
				t.Fatal("canonical scope lost its complete unavailable inventory or report language")
			}
		}
		if item.ContractID != "analyze-pr" {
			continue
		}
		binding := item.WorksetBinding
		ref := binding.Inputs[0]
		parts[ref.ID] = append(parts[ref.ID], item.ExecutionTarget.String())
		children[binding.ItemKey] = item.ID
		evidence[binding.ItemKey] = ref.ID
		if item.WorksetReceipt != nil {
			receipt = item.WorksetReceipt
		}
		if ref.Bytes <= 0 || ref.Bytes > outputLimit {
			t.Fatalf("wrong bounds for item %s: %d bytes", binding.ItemKey, ref.Bytes)
		}
		verified := item.Status == TaskDone && isVerifySuccess(item.VerifyResult)
		if verified == (exhaustOnePart && binding.ItemKey == failedKey) {
			t.Errorf("unexpected verification outcome for %s: %s (%s)", binding.ItemKey, item.Status, item.Detail)
		}
		if verified {
			verifiedParts = append(verifiedParts, item)
		}
	}
	// A readiness assessment and an inventory without patches each fit one part.
	wantParts := fileCount
	if readiness || largeInventory {
		wantParts = 1
	}
	if len(parts) != wantParts {
		t.Fatalf("workset covered %d parts; want %d, run error %v", len(parts), wantParts, runErr)
	}
	modelTargets := []string{"ollama/primary", "ollama/secondary"}
	if readiness {
		modelTargets = modelTargets[:1]
	}
	if receipt == nil || receipt.ItemCount != len(parts)*len(modelTargets) || !maps.Equal(receipt.Children, children) {
		t.Fatalf("incorrect workset receipt: %+v", receipt)
	}
	for ref, models := range parts {
		slices.Sort(models)
		if !slices.Equal(models, modelTargets) {
			t.Errorf("artifact %s reviewed by %v", ref, models)
		}
	}
	if publicationVisibility {
		assertPRPublicationResume(t, c, server.URL, logPath, lostPublication == "visible", func(reopened *Coordinator) { coordRef.Store(reopened) })
		return
	}
	if providerOutage {
		providerOffline.Store(true)
		if result := c.LastRunResult(); result.StopReason != StopReasonRunFailed {
			t.Fatalf("the provider outage did not persist an aborted delivery: %s", result.StopReason)
		}
		runID, workspace := c.LastRunResult().RunID, c.session.Workspace
		wantAccepted := len(c.taskTracker.TodoList().Items())
		profile := c.ExecutionProfile()
		session := cloneSession(c.session, workspace)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		reopen := func(session *TeamSession) (*Coordinator, *SessionData) {
			open, err := ReadResumeSource(workspace, "", runID)
			if err != nil || open.Session.WorkflowState != PhaseDone || open.Session.RunResult == nil {
				t.Fatalf("open interrupted review with verified workers: %v", err)
			}
			coord := newPRProviderCoordinator(t, session, server.URL)
			coord.providerBoundaryStart = func(context.Context, string) error {
				t.Error("offline report delivery tried to start the provider boundary")
				return errors.New("fixture provider unavailable during report delivery")
			}
			coord.SetExecutionProfile(profile)
			assessment, err := coord.AssessResumeSource(t.Context(), open)
			if err != nil || assessment.Accepted != wantAccepted || assessment.Resumable != 0 {
				t.Fatalf("preflight did not recognize pending report delivery: %+v (%v)", assessment, err)
			}
			if err := coord.AuthorizeSessionRestore(open); err != nil {
				t.Fatal(err)
			}
			coord.SetSessionData(open.Session)
			return coord, open.Session
		}
		broken := cloneSession(session, workspace)
		broken.ResultContracts = maps.Clone(session.ResultContracts)
		const schema = "schemas/pr-report-v2.json"
		contract := *broken.ResultContracts[schema]
		contract.finalReport = template.Must(template.New("report").Parse(`{{index . 999999}}`))
		broken.ResultContracts[schema] = &contract
		failedCoord, previous := reopen(broken)
		assertFailedWorksetReportDelivery(t, t.Context(), failedCoord, previous, &wireCalls, errWorksetReportDelivery, StopReasonRunFailed)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		contract.finalReport = template.Must(template.New("report").Funcs(template.FuncMap{
			"interrupt": func() (string, error) {
				cancel()
				return "", context.Canceled
			},
		}).Parse(`{{interrupt}}`))
		cancelledCoord, previous := reopen(broken)
		assertFailedWorksetReportDelivery(t, ctx, cancelledCoord, previous, &wireCalls, context.Canceled, StopReasonCancelled)

		refused, _ := reopen(session)
		assertCompletedWorksetResumeRefused(t, workspace, runID, refused.ContinueWithPrompt, &wireCalls)
		if err := refused.Close(); err != nil {
			t.Fatal(err)
		}

		c, _ = reopen(session)
		coordRef.Store(c)
		calls := wireCalls.Load()
		var resumeErr error
		report, resumeErr = c.Run(WithSessionResume(t.Context()), "Resume the review using completed reports.")
		if resumeErr != nil || c.LastRunResult() == nil || !c.LastRunResult().GoalSatisfied || wireCalls.Load() != calls {
			t.Fatalf("resume did not deliver the report from verified results: %v (%.500q)", resumeErr, report)
		}
	}
	var publishedBody string
	if oversizedPublication {
		// The publication keeps the leading findings and notes the truncation.
		publishedBody = assertPRPublicationCalls(t, logPath, true, "` source-0.go `:26", "## Evidence limitations", "## Report truncated")
	} else if publish {
		markers := []string{"- **" + prPublishedFinding + "**", "` source-1.go `:6", "ollama/secondary",
			"Verification evidence `sha256-", prPrimaryLimit, "## Missing or incomplete patches\n\n- " + prMissingPatch}
		if publishComment {
			publishedBody = assertPRPublicationWrite(t, prPublicationWrites(t, logPath), commentMethod, commentEndpoint, "", markers...)
			if prTruncationNotice.MatchString(publishedBody) {
				t.Fatal("GitHub comment did not receive the complete review")
			}
		} else {
			publishedBody = assertPRPublicationCalls(t, logPath, true, markers...)
		}
		if !strings.Contains(report, "Published review: "+publicationURL) {
			t.Fatalf("missing verified publication URL: %.500q", report)
		}
	}
	if !exhaustOnePart {
		verifyPRReviewDelivery(t, scenario, report, evidence, inventoryReport, unavailablePathPrefix, readinessReport)
		if strings.Contains(report, "omitted all findings") {
			t.Fatal("the terminal report used coordinator prose instead of the verified report")
		}
	}
	if !c.TerminalLifecycleConfirmed() {
		t.Fatalf("finish did not commit the terminal result: %v", c.terminalLifecycleErr)
	}
	runID := c.LastRunResult().RunID
	workspace := c.session.Workspace
	if publish {
		assertPRPublicationReport(t, workspace, runID, publicationURL)
	}
	if scenario == "source exhausted" {
		events, err := readValidatedEventJournal(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(events, func(event RunEvent) bool {
			return event.Type == string(EventRunFinished) && event.RunID == runID
		})
		if index < 0 {
			t.Fatal("source-exhausted review has no terminal event")
		}
		saved, err := LoadRunReport(t.Context(), workspace, events[index].ID)
		if err != nil {
			t.Fatal(err)
		}
		detailIdx := slices.IndexFunc(saved.Sections, func(section RunReportSection) bool {
			return section.ID == "review-detail"
		})
		if detailIdx < 0 {
			t.Fatalf("missing review-detail section: %+v", saved.Sections)
		}
		detail := saved.Sections[detailIdx].Markdown
		for _, want := range []string{"source-0.go", "source-1.go", "### Inconclusive candidates", "every allowed attempt to read the file at the frozen revision"} {
			if !strings.Contains(detail, want) {
				t.Errorf("detail report section missing %q:\n%s", want, detail)
			}
		}
	}
	profile := c.ExecutionProfile()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	// Reload the exact branch lineage through the ordinary resume source.
	// The old coordinator and its task and result caches are closed.
	source, err := ReadResumeSource(workspace, "", runID)
	if err != nil {
		t.Fatalf("read persisted review evidence: %v", err)
	}
	final := source.Session.RunResult
	if final == nil || final.RunID != runID {
		t.Fatalf("the original terminal report was not replayed; recovery reason: %q", source.Session.RecoveryReason)
	}
	if final.GoalSatisfied == exhaustOnePart {
		t.Fatalf("the stored terminal report lost its original outcome or attributed finding: %s, goal_satisfied=%t", final.Outcome, final.GoalSatisfied)
	}
	if !exhaustOnePart {
		verifyPRReviewDelivery(t, scenario, final.Response, evidence, inventoryReport, unavailablePathPrefix, readinessReport)
	}
	if publish {
		assertPRPublicationSaved(t, publishedBody, final.Response, publicationURL, final.RunID)
	}
	c = newPRProviderCoordinator(t, cloneSession(c.session, workspace), server.URL)
	c.SetExecutionProfile(profile)
	if err := c.AuthorizeSessionRestore(source); err != nil {
		t.Fatal(err)
	}
	c.SetSessionData(source.Session)
	if !exhaustOnePart && !oversizedPublication {
		assertCompletedWorksetResumeRefused(t, workspace, runID, c.Run, &wireCalls)
	}
	c.initEventStore()
	snapshot := c.RunInputSnapshot()
	if snapshot == nil {
		t.Fatal("review input snapshot was not persisted")
	}
	c.executionRunID = snapshot.RunID
	c.taskTracker.TodoList().SetRunID(snapshot.RunID)
	if err := c.SetAcceptanceSpec(*c.session.Config.AcceptanceSpec); err != nil {
		t.Fatal(err)
	}
	worker := scriptWorker(textTurn("must never rerun already accepted reviews"))
	c.workerAgentOverride = worker
	ctx := WithSessionResume(t.Context())
	for _, item := range verifiedParts {
		restored := c.todoItemByID(item.ID)
		if restored == nil || restored.Status != TaskDone || !isVerifySuccess(restored.VerifyResult) {
			t.Fatalf("replay did not restore completed verification for %s", item.WorksetBinding.ItemKey)
		}
		if restored.TypedResult == nil || restored.TypedResult.StructuredPayload == nil ||
			restored.TypedResult.StructuredPayload.SHA256 != item.TypedResult.StructuredPayload.SHA256 {
			t.Fatalf("replay changed the verified payload for %s", item.WorksetBinding.ItemKey)
		}
		if !sameCanonicalEvidence(restored.WorksetBinding, item.WorksetBinding) {
			t.Fatalf("replay changed the workset binding for %s", item.WorksetBinding.ItemKey)
		}
		if !sameCanonicalEvidence(recoveredEvidenceReceipt(restored, snapshot), recoveredEvidenceReceipt(item, snapshot)) {
			t.Fatalf("replay changed the accepted execution receipt for %s", item.WorksetBinding.ItemKey)
		}
		if err := c.validateCompletedResumeEvidence(ctx, restored, snapshot); err != nil {
			t.Errorf("reopened result cannot be reused for %s: %v", item.WorksetBinding.ItemKey, err)
		}
	}
	acceptance, err := c.runTeamAcceptance(ctx)
	wantAcceptanceFailure := exhaustOnePart
	if acceptance == nil || acceptance.Passed == wantAcceptanceFailure || (err != nil) != wantAcceptanceFailure || worker.Calls() != 0 {
		t.Errorf("replayed acceptance = %+v (%v), worker calls = %d", acceptance, err, worker.Calls())
	}
	calls, err := os.ReadFile(logPath)
	wantCollections := 1
	if readiness {
		wantCollections = 0
	}
	if err != nil || strings.Count(string(calls), "/pulls/62/files") != wantCollections {
		t.Fatalf("expected %d GitHub patch collections: %s (%v)", wantCollections, calls, err)
	}
	if publishComment {
		assertPRPublicationWrite(t, prPublicationWrites(t, logPath), commentMethod, commentEndpoint, "")
	} else {
		assertPRPublicationCalls(t, logPath, publish)
	}
	if sourceRetry || sourceExhausted {
		// Each frozen file is read once, plus the retries that the injected failures force.
		reads := map[string]int{}
		for line := range strings.SplitSeq(string(calls), "\n") {
			if _, rest, ok := strings.Cut(line, "contents/"); ok {
				reads[strings.SplitN(rest, "?", 2)[0]]++
			}
		}
		total := 0
		for path, n := range reads {
			total += n
			if n > 3 {
				t.Errorf("%s was read %d times; want at most 3 attempts", path, n)
			}
		}
		if sourceRetry && total != len(reads)+1 {
			t.Errorf("one injected failure should cost one retry: %v", reads)
		}
		if sourceExhausted && total != 3*len(reads) {
			t.Errorf("persistent failure should stop at three attempts per file: %v", reads)
		}
	}
}

func assertCompletedWorksetResumeRefused(t *testing.T, workspace, runID string, resume func(context.Context, string) (string, error), wireCalls *atomic.Int64) {
	t.Helper()
	before, err := ReadResumeSource(workspace, "", runID)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, exists, err := LoadSessionReadOnly(workspace)
	if err != nil || !exists {
		t.Fatalf("read checkpoint before refusing resume: exists=%t, error=%v", exists, err)
	}
	calls := wireCalls.Load()
	if _, err := resume(WithSessionResume(t.Context()), "Resume the finished review."); err == nil || !strings.Contains(err.Error(), "workflow is already complete") {
		t.Fatalf("resume did not refuse the terminal workflow: %v", err)
	}
	reopened, err := ReadResumeSource(workspace, "", runID)
	if err != nil {
		t.Fatal(err)
	}
	after, exists, err := LoadSessionReadOnly(workspace)
	if err != nil || !exists {
		t.Fatalf("read checkpoint after refusing resume: exists=%t, error=%v", exists, err)
	}
	if reopened.eventHash != before.eventHash || !sameCanonicalEvidence(checkpoint, after) || wireCalls.Load() != calls {
		t.Fatalf("refusing resume changed event head=%t, checkpoint=%t, provider calls=%d",
			reopened.eventHash != before.eventHash, !sameCanonicalEvidence(checkpoint, after), wireCalls.Load()-calls)
	}
}

func assertFailedWorksetReportDelivery(t *testing.T, ctx context.Context, c *Coordinator, previous *SessionData, wireCalls *atomic.Int64, wantErr error, wantReason StopReason) {
	t.Helper()
	assistantEntries := func(entries []SessionEntry) int {
		count := 0
		for _, entry := range entries {
			if entry.Role == "assistant" {
				count++
			}
		}
		return count
	}
	beforeEntries, beforeCalls := assistantEntries(previous.Entries), wireCalls.Load()
	var successEvent atomic.Bool
	c.SetStatusReporter(func(event StatusEvent) {
		if event.Type == "done" && event.Message == "verified workset finalized" {
			successEvent.Store(true)
		}
	})
	report, err := c.Run(WithSessionResume(ctx), "Resume the review using a broken template.")
	result := c.LastRunResult()
	if !errors.Is(err, wantErr) || report != "" || result == nil ||
		result.StopReason != wantReason || result.GoalSatisfied || successEvent.Load() || wireCalls.Load() != beforeCalls {
		t.Fatalf("failed report rendered or completed successfully: report=%.200q error=%v", report, err)
	}
	saved, exists, err := LoadSessionReadOnly(c.session.Workspace)
	if err != nil || !exists || assistantEntries(saved.Entries) != beforeEntries+1 {
		t.Fatalf("failed delivery should write one assistant entry: exists=%v, err=%v", exists, err)
	}
	if status := readProjectedStatus(t, c.session.Workspace, "coordinator"); !strings.Contains(status, "status: error") {
		t.Errorf("failed delivery has unexpected coordinator status: %s", status)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func verifyPRReviewDelivery(t *testing.T, scenario, report string, evidence map[string]string, inventoryReport, unavailablePathPrefix, readinessReport string) {
	t.Helper()
	switch scenario {
	case "oversized publication":
		// GitHub receives a truncated body; the delivered report keeps every finding.
		for _, detail := range []string{"Published review: https://github.com/kjelly/hufu/issues/99", "` source-0.go `:26", "` source-1.go `:26", "GitHub publication must preserve this finding locally"} {
			if !strings.Contains(report, detail) {
				t.Errorf("delivered report omitted %q", detail)
			}
		}
	case "publish", "create PR comment", "update PR comment", "source retry":
		for _, location := range []string{"` source-0.go `:5", "` source-0.go `:6", "` source-1.go `:5", "` source-1.go `:6"} {
			_, entry, found := strings.Cut(report, location)
			entry, _, _ = strings.Cut(entry, "\n- **")
			if !found || !strings.Contains(entry, "ollama/primary · ollama/secondary") || !strings.Contains(entry, "Verification evidence `sha256-") {
				t.Errorf("the final review lost the dual-model finding or evidence at %s", location)
			}
		}
		verifyPRReviewSources(t, report)
	case "source exhausted":
		// Default report summarizes inconclusive counts without exposing individual unconfirmed candidates.
		for _, path := range []string{"source-0.go", "source-1.go"} {
			if strings.Contains(report, path) {
				t.Errorf("default report leaked unconfirmed candidate path %s", path)
			}
		}
		if !strings.Contains(report, "## Actionable findings\n\nNo actionable findings confirmed.") ||
			!strings.Contains(report, "Inconclusive candidates:") ||
			!strings.Contains(report, "hufu results report --team hufu-pr") ||
			strings.Contains(report, "<details>") {
			t.Errorf("exhausted source lookup did not produce concise default summary: %.800q", report)
		}
	case "large unavailable inventory":
		if !strings.Contains(report, inventoryReport) || !strings.Contains(report, "GitHub 省略或截斷修補檔 · 96") ||
			!strings.Contains(report, unavailablePathPrefix+"095-") {
			t.Fatal("the report lost localized analysis or receipt-owned evidence gaps")
		}
	case "localized readiness", "explicit language readiness":
		if !strings.Contains(report, "## GitHub 合併就緒判定") || !strings.Contains(report, "**blocked**") ||
			!strings.Contains(report, "GitHub 未回傳檢查結果") {
			t.Fatal("delivered report lost its localized readiness verdict or gap labels")
		}
	default:
		verifyPRReviewFindings(t, report, evidence)
		verifyPRReviewSources(t, report)
	}
}

func prReviewResult(t *testing.T, key, path string, firstLine, count int, lastFinding, limitation, detail string) string {
	t.Helper()
	var findings []map[string]any
	for i := range count {
		line := firstLine + i
		summary := fmt.Sprintf("Finding on line %d", line)
		if i == count-1 {
			summary = lastFinding
			if lastFinding == prDistinctFinding {
				line = firstLine
			}
		}
		findings = append(findings, map[string]any{
			"path": path, "line": line, "side": "new", "severity": "warning",
			"summary": summary, "detail": detail, "evidence": []string{key},
		})
	}
	encoded, err := json.Marshal(map[string]any{
		"status": "completed_with_gaps", "summary": "Reviewed the assigned source part and found defects",
		"structured_payload": map[string]any{
			"report": "Reviewed the added source and found actionable defects.", "findings": findings,
			"limitations": []map[string]string{{"kind": "other", "impact": limitation}}, "requests": []any{}, "context_status": "sufficient",
		},
	})
	if err != nil {
		t.Error(err)
	}
	return string(encoded)
}

func writePRCoordinatorTool(t *testing.T, w http.ResponseWriter, model, name, args string, call int64) {
	t.Helper()
	toolCall := map[string]any{"index": 0, "type": "function",
		"id": fmt.Sprintf("review-call-%d", call), "function": map[string]any{"name": name, "arguments": args}}
	writeNativeRepairStream(t, w, map[string]any{"role": "assistant", "tool_calls": []any{toolCall}}, "tool_calls", model)
}

func verifyPRReviewFindings(t *testing.T, response string, evidence map[string]string) {
	t.Helper()
	for _, finding := range []struct{ item, model, summary, location, limit string }{
		{prPrimaryKey, "ollama/primary", prPrimaryFinding, "` source-0.go `:12", prPrimaryLimit},
		{prDenseKey, "ollama/secondary", prLateFinding, "` source-2.go `:18", prLateLimit},
	} {
		_, entry, found := strings.Cut(response, "- **"+finding.summary+"**")
		entry, _, _ = strings.Cut(entry, "\n- **")
		if !found || evidence[finding.item] == "" || !strings.Contains(response, finding.limit) ||
			!strings.Contains(entry, finding.location) || !strings.Contains(entry, finding.model) ||
			!strings.Contains(entry, "Verification evidence `sha256-") {
			t.Errorf("the final review lost the verified finding, attribution, or evidence for %s", finding.item)
		}
	}
	sharedHeading := "- **" + prSharedFinding + "**"
	_, shared, _ := strings.Cut(response, sharedHeading)
	shared, _, _ = strings.Cut(shared, "\n- **")
	_, distinct, _ := strings.Cut(response, "- **"+prDistinctFinding+"**")
	distinct, _, _ = strings.Cut(distinct, "\n- **")
	if strings.Count(response, sharedHeading) != 1 || !strings.Contains(shared, "ollama/primary") ||
		!strings.Contains(shared, "ollama/secondary") || !strings.Contains(distinct, "` source-0.go `:5") ||
		strings.Contains(distinct, "ollama/primary") {
		t.Fatal("the report did not group identical findings while preserving a distinct finding at the same location")
	}
}
