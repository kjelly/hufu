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
	"sync"
	"sync/atomic"
	"testing"
	"text/template"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/tools"
)

const (
	prDenseKey        = "kjelly/hufu#62/part-7/model-2"
	prPrimaryKey      = "kjelly/hufu#62/part-1/model-1"
	prSharedKey       = "kjelly/hufu#62/part-1/model-2"
	prSharedFinding   = "Finding on line 5"
	prDistinctFinding = "Different finding at the same location"
	prLateFinding     = "Late finding on the added lines"
	prLateLimit       = "No callers outside the PR diff were inspected."
	prPrimaryFinding  = "Independent defect in the first part"
	prPrimaryLimit    = "Generated source was outside this part."
)

func TestHufuPRReviewerSubmitsOncePerModelWithIndependentEffort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const glm = "glm-5.3-flash:cloud"
	const namespaced = "vendor/reviewer:tag"
	t.Run("cloud pair", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{deepseek, glm}, map[string]string{deepseek: "none", glm: "low"})
	})
	t.Run("namespaced model", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{namespaced, glm}, map[string]string{namespaced: "high", glm: "low"},
			func(session *TeamSession, providerURL string) {
				session.Agents["reviewer"].ReasoningEffortByModel["ollama/"+namespaced] = "high"
				session.Config.Providers = map[string]config.ProviderConfig{
					"vendor": {ProviderURL: providerURL + "/unexpected-provider/v1"},
				}
			})
	})
}

func testHufuPRReviewerSubmissions(t *testing.T, models []string, efforts map[string]string, configure ...func(*TeamSession, string)) {
	t.Helper()
	checkout, _ := fakePRLookupCheckout(t, nil)
	var coordinator atomic.Pointer[Coordinator]
	var requestsMu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/unexpected-provider/") {
			t.Error("namespaced Ollama model switched to a different provider")
			http.Error(w, "unexpected provider", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request struct {
			Model           string          `json:"model"`
			Messages        json.RawMessage `json:"messages"`
			Tools           json.RawMessage `json:"tools"`
			ReasoningEffort string          `json:"reasoning_effort"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		wantEffort := efforts[request.Model]
		if wantEffort == "" || request.ReasoningEffort != wantEffort || !strings.Contains(string(request.Tools), submitResultToolName) {
			t.Errorf("unexpected reviewer request for %q with effort %q", request.Model, request.ReasoningEffort)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		requestsMu.Lock()
		requests[request.Model]++
		turn := requests[request.Model]
		requestsMu.Unlock()
		switch turn {
		case 1:
			for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
				if item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 {
					args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, item.WorksetBinding.Inputs[0].ID)
					writePRCoordinatorTool(t, w, request.Model, "view_artifact", args, int64(turn))
					return
				}
			}
		case 2:
			if !strings.Contains(string(request.Messages), "review-call-1") {
				t.Error("the submission turn did not retain the artifact read")
			}
			writePRCoordinatorTool(t, w, request.Model, submitResultToolName,
				`{"status":"success","summary":"Reviewed the assigned source part","structured_payload":{"report":"The reviewed diff has no actionable defect.","findings":[],"limitations":[]}}`, int64(turn))
			return
		}
		t.Errorf("unexpected turn %d for %s", turn, request.Model)
		http.Error(w, "unexpected turn", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	selectors := make([]string, 0, len(models))
	for _, model := range models {
		selectors = append(selectors, "ollama/"+model)
	}
	c := newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, selectors, func(session *TeamSession) {
		for _, apply := range configure {
			apply(session, server.URL)
		}
	})
	coordinator.Store(c)
	ctx, _ := startPRReviewTestRun(t, c)
	for _, contractID := range []string{"fetch-pr", "analyze-pr"} {
		output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: contractID, Goal: contractID}})
		if err != nil {
			t.Fatalf("%s: %v (%s)", contractID, err, output)
		}
	}
	events, err := c.EventJournal().ReadEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settlements := map[string]int{}
	for _, event := range events {
		if event.Type != string(EventProviderInvocationSettled) {
			continue
		}
		record, err := decodeProviderInvocationSettlement(event)
		if err != nil || event.Attempt == 0 || record.FinishReason != fantasy.FinishReasonToolCalls {
			t.Fatalf("settlement for task %s = %+v, %v (attempt %d)", event.TaskID, record, err, event.Attempt)
		}
		settlements[event.TaskID]++
	}
	items := 0
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID != "analyze-pr" {
			continue
		}
		items++
		if item.Status != TaskDone || item.TypedResult == nil || len(item.TypedResult.FilesRead) == 0 || settlements[item.ID] != 2 {
			t.Errorf("task %s did not complete with observed reads and two provider calls, status %s, calls %d", item.ID, item.Status, settlements[item.ID])
		}
	}
	if items != len(models) {
		t.Fatalf("review tasks = %d, want %d", items, len(models))
	}
}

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
	for _, scenario := range []string{"finish", "coordinator output exhaustion", "provider outage and resume", "worker output exhaustion", "large unavailable inventory", "localized readiness", "explicit language readiness"} {
		t.Run(scenario, func(t *testing.T) {
			testHufuPRReviewParts(t, scenario)
		})
	}
}

func testHufuPRReviewParts(t *testing.T, scenario string) {
	t.Helper()
	exhaustOnePart := scenario == "worker output exhaustion"
	providerOutage := scenario == "provider outage and resume"
	largeInventory := scenario == "large unavailable inventory"
	explicitLanguage := scenario == "explicit language readiness"
	readiness := scenario == "localized readiness" || explicitLanguage
	const unavailablePathPrefix = "unavailable-marker-"
	const readinessReport = "已核對 GitHub 的合併訊號。"
	const inventoryReport = "已檢視分派的檔案清單。"
	checkout, logPath := fakePRLookupCheckout(t, nil)
	const fileCount = 7
	const outputLimit = 32 << 10 // The fixture cannot deliver a report above this work size.
	var files []map[string]any
	for i := range fileCount {
		files = append(files, map[string]any{
			"filename": fmt.Sprintf("source-%d.go", i), "status": "added", "additions": 180,
			"patch": "@@ -0,0 +1,180 @@\n" + strings.Repeat("+// "+strings.Repeat("review code ", 8)+"\n", 180),
		})
	}
	if largeInventory {
		files = nil
		for i := range 96 {
			files = append(files, map[string]any{
				"filename": fmt.Sprintf("%s%03d-%s.bin", unavailablePathPrefix, i, strings.Repeat("long-subdirectory/", 52)),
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
			switch call {
			case 1:
				writePRCoordinatorTool(t, w, request.Model, "finish", `{"response":"premature success"}`, call)
			case 2:
				if !strings.Contains(messages, "cannot finish") {
					t.Error("premature finish was not rejected before dispatch")
				}
				writePRCoordinatorTool(t, w, request.Model, "agent", `{"tasks":[{"agent":"reviewer","goal":"Fetch the frozen scope","contract_id":"fetch-pr"}]}`, call)
			case 3:
				writePRCoordinatorTool(t, w, request.Model, "agent", `{"tasks":[{"agent":"reviewer","goal":"Review each assigned part","contract_id":"analyze-pr"}]}`, call)
			default:
				if providerOutage {
					http.Error(w, "fixture coordinator provider failed after verification", http.StatusBadRequest)
				} else if scenario == "finish" {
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
		ref := binding.Inputs[0]
		view := c.gatePolicyTools([]fantasy.AgentTool{tools.NewArtifactViewTool(tools.WithArtifactOpener(c.openArtifactRef))})[0]
		const readSize = 16 << 10
		key := ""
		var artifactContents strings.Builder
		for offset := int64(0); offset < ref.Bytes; offset += readSize {
			token := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":%d}`, ref.ID, offset, readSize)
			read, err := view.Run(ctx, fantasy.ToolCall{ID: fmt.Sprint(offset), Name: "view_artifact", Input: token})
			if err != nil || read.IsError {
				return nil, fmt.Errorf("read PR artifact: %s (%v)", read.Content, err)
			}
			artifactContents.WriteString(read.Content)
			for line := range strings.SplitSeq(read.Content, "\n") {
				if strings.HasPrefix(line, evidenceKeyPrefix) {
					key = strings.Fields(line)[0]
				}
			}
		}
		if ref.Bytes > outputLimit || (exhaustOnePart && binding.ItemKey == failedKey) {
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
		switch {
		case largeInventory:
			report = fmt.Sprintf(`{"status":"success","summary":"Reviewed the assigned source part","structured_payload":{"report":%q,"findings":[],"limitations":[]}}`, inventoryReport)
		case readiness:
			report = fmt.Sprintf(`{"status":"completed_with_gaps","summary":"Reviewed the assigned source part","structured_payload":{"report":%q,"findings":[],"limitations":["GitHub 的檢查和討論串資料不完整。"]}}`, readinessReport)
		case binding.ItemKey == prDenseKey:
			report = prReviewResult(t, key, "source-6.go", 11, 28, prLateFinding, prLateLimit)
		case binding.ItemKey == prPrimaryKey:
			report = prReviewResult(t, key, "source-0.go", 5, 28, prPrimaryFinding, prPrimaryLimit)
		case binding.ItemKey == prSharedKey:
			report = prReviewResult(t, key, "source-0.go", 5, 2, prDistinctFinding, prPrimaryLimit)
		}
		submit := c.gatePolicyTools([]fantasy.AgentTool{&submitResultTool{coordinator: c, todoID: id}})[0]
		result, err := submit.Run(ctx, fantasy.ToolCall{ID: "submit-pr", Name: submitResultToolName, Input: report})
		if err != nil || result.IsError {
			return nil, fmt.Errorf("submit PR result: %s (%v)", result.Content, err)
		}
		return reviewTurn("", reviewStep("", fantasy.FinishReasonToolCalls)), nil
	}})
	report, runErr := c.Run(t.Context(), prompt)
	if (runErr != nil) != (exhaustOnePart || providerOutage) {
		t.Fatalf("unexpected review outcome after %d coordinator calls: %v (%.500q)", coordinatorCalls.Load(), runErr, report)
	}
	if (exhaustOnePart || providerOutage) && (c.LastRunResult() == nil || c.LastRunResult().GoalSatisfied) {
		t.Fatalf("review unexpectedly reported success after interruption: %+v", c.LastRunResult())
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
	if readiness && len(parts) != 1 || largeInventory && len(parts) < 3 || !readiness && !largeInventory && len(parts) != fileCount {
		t.Fatalf("workset covered %d parts; want %d, run error %v", len(parts), fileCount, runErr)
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
	if providerOutage {
		providerOffline.Store(true)
		if result := c.LastRunResult(); result.StopReason != StopReasonRunFailed {
			t.Fatalf("the provider outage did not persist an aborted delivery: %s", result.StopReason)
		}
		runID, workspace := c.LastRunResult().RunID, c.session.Workspace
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
			if err != nil || assessment.Accepted != len(children)+1 || assessment.Resumable != 0 {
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
		assertFailedWorksetReportDelivery(t, failedCoord, previous, &wireCalls)

		refused, _ := reopen(session)
		assertCompletedWorksetResumeRefused(t, workspace, runID, refused.ContinueWithPrompt, &wireCalls)
		if err := refused.Close(); err != nil {
			t.Fatal(err)
		}

		c, _ = reopen(session)
		calls := wireCalls.Load()
		var resumeErr error
		report, resumeErr = c.Run(WithSessionResume(t.Context()), "Resume the review using completed reports.")
		if resumeErr != nil || c.LastRunResult() == nil || !c.LastRunResult().GoalSatisfied || wireCalls.Load() != calls {
			t.Fatalf("resume did not deliver the report from verified results: %v (%.500q)", resumeErr, report)
		}
	}
	if !exhaustOnePart {
		verifyPRReviewDelivery(t, scenario, report, evidence, inventoryReport, unavailablePathPrefix, readinessReport)
		if strings.Contains(report, "omitted all findings") || strings.Count(report, "## kjelly/hufu#62") != len(children) {
			t.Fatal("the terminal report did not render every accepted child")
		}
	}
	if !c.TerminalLifecycleConfirmed() {
		t.Fatalf("finish did not commit the terminal result: %v", c.terminalLifecycleErr)
	}
	runID := c.LastRunResult().RunID
	workspace := c.session.Workspace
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
	c = newPRProviderCoordinator(t, cloneSession(c.session, workspace), server.URL)
	c.SetExecutionProfile(profile)
	if err := c.AuthorizeSessionRestore(source); err != nil {
		t.Fatal(err)
	}
	c.SetSessionData(source.Session)
	if !exhaustOnePart {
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
	if acceptance == nil || acceptance.Passed == exhaustOnePart || (err != nil) != exhaustOnePart || worker.Calls() != 0 {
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

func assertFailedWorksetReportDelivery(t *testing.T, c *Coordinator, previous *SessionData, wireCalls *atomic.Int64) {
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
	report, err := c.Run(WithSessionResume(t.Context()), "Resume the review using a broken template.")
	result := c.LastRunResult()
	if !errors.Is(err, errWorksetReportDelivery) || report != "" || result == nil ||
		result.StopReason != StopReasonRunFailed || result.GoalSatisfied || successEvent.Load() || wireCalls.Load() != beforeCalls {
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
	case "large unavailable inventory":
		if !strings.Contains(report, inventoryReport) || !strings.Contains(report, "GitHub omitted or truncated 96 file patches.") ||
			!strings.Contains(report, unavailablePathPrefix+"095-") {
			t.Fatal("the report lost localized analysis or receipt-owned evidence gaps")
		}
	case "localized readiness", "explicit language readiness":
		if !strings.Contains(report, readinessReport) || !strings.Contains(report, "Readiness: blocked") {
			t.Fatal("delivered report lost its localized analysis or the observed readiness verdict")
		}
	default:
		verifyPRReviewFindings(t, report, evidence)
	}
}

func prReviewResult(t *testing.T, key, path string, firstLine, count int, lastFinding, limitation string) string {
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
			"summary": summary, "detail": strings.Repeat("Added code has the same trigger and impact. ", 24), "evidence": []string{key},
		})
	}
	encoded, err := json.Marshal(map[string]any{
		"status": "completed_with_gaps", "summary": "Reviewed the assigned source part and found defects",
		"structured_payload": map[string]any{
			"report": "Reviewed the added source and found actionable defects.", "findings": findings,
			"limitations": []string{limitation},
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
		{prPrimaryKey, "ollama/primary", prPrimaryFinding, "source-0.go:32 (new)", prPrimaryLimit},
		{prDenseKey, "ollama/secondary", prLateFinding, "source-6.go:38 (new)", prLateLimit},
	} {
		heading := "## " + finding.item + " (" + finding.model + ")"
		_, section, ok := strings.Cut(response, heading)
		section, _, _ = strings.Cut(section, "\n## ")
		_, entry, found := strings.Cut(response, "- **warning** "+finding.summary+"\n")
		entry, _, _ = strings.Cut(entry, "\n- **")
		if !ok || !found || evidence[finding.item] == "" || !strings.Contains(section, finding.limit) ||
			!strings.Contains(entry, finding.location) || !strings.Contains(entry, evidence[finding.item]) ||
			!strings.Contains(entry, finding.model+" ("+finding.item+")") {
			t.Errorf("the final review lost the original finding, attribution or evidence for %s", finding.item)
		}
	}
	sharedHeading := "- **warning** " + prSharedFinding + "\n"
	_, shared, _ := strings.Cut(response, sharedHeading)
	shared, _, _ = strings.Cut(shared, "\n- **")
	_, distinct, _ := strings.Cut(response, "- **warning** "+prDistinctFinding+"\n")
	distinct, _, _ = strings.Cut(distinct, "\n- **")
	if strings.Count(response, sharedHeading) != 1 || !strings.Contains(shared, "ollama/primary ("+prPrimaryKey+")") ||
		!strings.Contains(shared, "ollama/secondary ("+prSharedKey+")") || !strings.Contains(shared, evidence[prPrimaryKey]) ||
		!strings.Contains(shared, evidence[prSharedKey]) || !strings.Contains(distinct, "source-0.go:5 (new)") ||
		strings.Contains(distinct, "ollama/primary") {
		t.Fatal("the report did not group identical findings while preserving a distinct finding at the same location")
	}
}
