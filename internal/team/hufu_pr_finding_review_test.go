package team

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/tools"
)

func TestHufuPRFindingReview(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		dual         bool
		candidates   int
	}{
		{"readiness uses the observed verdict", "assess_readiness", false, 0},
		{"dual review without findings", "review", true, 0},
		{"dual review with verified and inconclusive findings", "review", true, 7},
		{"localized dual review with shared and distinct defects", "review", true, 9},
		{"dual review at the 60-candidate limit", "review", true, 60},
		{"default reviewer without an explicit model selection", "review", false, 6},
		{"non-review summary", "summarize", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { testHufuPRFindingReview(t, tc.action, tc.dual, tc.candidates) })
	}
}

func testHufuPRFindingReview(t *testing.T, action string, dual bool, wantCount int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	checkout, logPath := fakePRLookupCheckout(t, nil)
	localized := wantCount == 9 || action == "assess_readiness"
	if action == "assess_readiness" {
		t.Setenv("PR_LOOKUP_STATE", "OPEN")
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	session, err := LoadTeam(filepath.Join(filepath.Dir(source), "..", "..", ".agent-teams", "hufu-pr"), nil, nil, DefaultProviderRegistry)
	if err != nil {
		t.Fatal(err)
	}
	session.Workspace = t.TempDir()
	if err := session.SetCompatibilityWorkspaceScope(checkout); err != nil {
		t.Fatal(err)
	}
	session.Config.MaxCoordinatorTurns = 1
	session.Config.WorkerModel = "ollama/primary"
	session.Config.CoordinatorModel = "ollama/primary"
	session.Config.Generation.ContextWindow = 131072
	collected := make(chan string, 8)
	reportPattern := regexp.MustCompile(`fixture-report:([a-zA-Z0-9+/=]+)`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request struct {
			Model    string `json:"model"`
			Messages any    `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if !strings.Contains(fmt.Sprint(request.Messages), resultCollectorTextSystem) {
			t.Error("expected the data-only collector")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		match := reportPattern.FindStringSubmatch(fmt.Sprint(request.Messages))
		if len(match) != 2 {
			t.Error("collector did not receive the fixture report")
			http.Error(w, "missing report", http.StatusBadRequest)
			return
		}
		report, err := base64.StdEncoding.DecodeString(match[1])
		if err != nil {
			t.Error(err)
			http.Error(w, "invalid report", http.StatusBadRequest)
			return
		}
		if strings.Contains(string(report), `"findings"`) {
			collected <- request.Model
		} else if dual && strings.Contains(string(report), `"decisions"`) && request.Model != "verifier" {
			t.Errorf("verification collector used target %q", request.Model)
		}
		writeNativeRepairStream(t, w, map[string]any{"content": string(report)}, "stop", request.Model)
	}))
	t.Cleanup(server.Close)

	modelsInPolicy := []config.ModelEntry{{ID: "ollama/primary"}, {ID: "ollama/secondary"}, {ID: "ollama/verifier"}}
	c, err := NewCoordinator(session, server.URL+"/v1", "", nil, modelsInPolicy, RoleModels{}, session.Config.MaxConcurrent, false, false, false, nil, nil, nil, false, "", true, false, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.providerBoundaryStart = func(context.Context, string) error { return nil }
	c.SetRunInputInvocationDir(checkout)
	var assignments []RunInputAssignment
	prompt := "Review kjelly/hufu#62"
	if localized {
		prompt = "請用繁體中文審查 kjelly/hufu#62"
		if action == "assess_readiness" {
			prompt = "請用繁體中文評估 kjelly/hufu#62 是否可合併"
		}
		c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, _ SemanticRunInputRequest) (json.RawMessage, error) {
			return fmt.Appendf(nil, `{"action":%q,"repository":"kjelly/hufu","number":62,"report_language":"zh-Hant"}`, action), nil
		}))
	} else {
		assignments = append(assignments, RunInputAssignment{
			Name: "pr.target", RawValue: fmt.Appendf(nil, `{"action":%q,"repository":"kjelly/hufu","number":62}`, action), Source: RunInputSourceCLI,
		})
	}
	if dual {
		assignments = append(assignments, RunInputAssignment{Name: "pr.review-models", RawValue: []byte(`["ollama/primary","ollama/secondary"]`), Source: RunInputSourceCLI})
	}
	if dual && wantCount > 0 {
		assignments = append(assignments, RunInputAssignment{Name: "pr.verifier-model", RawValue: []byte(`"ollama/verifier"`), Source: RunInputSourceCLI})
	}
	c.SetRunInputAssignments(assignments)
	c.SetSessionData(NewSession())
	ctx, endRun := c.beginInvocationExecutionRun(t.Context())
	t.Cleanup(endRun)
	if err := c.AdmitExecutionPolicy(); err != nil {
		t.Fatal(err)
	}
	if err := c.resolveRunInputsForInvocation(ctx, prompt); err != nil {
		t.Fatal(err)
	}
	if err := c.phaseWorkflow.Start(); err != nil {
		t.Fatal(err)
	}
	dispatch := func(ctx context.Context, id string, sources ...string) (string, error) {
		agent := "reviewer"
		if id == "verify-findings" {
			agent = "finding-verifier"
		}
		return c.ExecuteTasks(ctx, []TaskDef{{Agent: agent, ContractID: id, Goal: id, EvidenceFrom: sources}})
	}
	if output, err := dispatch(ctx, "fetch-pr"); err != nil {
		t.Fatalf("fetch-pr: %v (%s)", err, output)
	}
	taskIDs := func(contract string) []string {
		var ids []string
		for _, item := range c.taskTracker.TodoList().Items() {
			if item.ContractID == contract {
				ids = append(ids, item.ID)
			}
		}
		return ids
	}
	fetchIDs := taskIDs("fetch-pr")
	workers := make(chan *TodoItem, 2)
	release := make(chan struct{})
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, _ fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		item := c.todoItemByID(id)
		if item.ContractID == "analyze-pr" {
			workers <- item
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		view := c.gatePolicyTools([]fantasy.AgentTool{tools.NewArtifactViewTool(tools.WithArtifactOpener(c.openArtifactRef))})[0]
		if item.WorksetBinding != nil {
			for i, ref := range item.WorksetBinding.Inputs {
				read, err := view.Run(ctx, fantasy.ToolCall{ID: fmt.Sprint("read-", i), Name: "view_artifact", Input: fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, ref.ID)})
				if err != nil || read.IsError {
					return nil, fmt.Errorf("read PR artifact: %s (%v)", read.Content, err)
				}
			}
		}
		if localized && item.WorksetBinding != nil &&
			(item.WorksetBinding.Bindings["report_language"] != "zh-Hant" || !strings.Contains(item.Desc, "zh-Hant")) {
			return nil, fmt.Errorf("report language was lost before %s: %s", item.ContractID, item.Desc)
		}
		payload := map[string]any{}
		switch item.ContractID {
		case "analyze-pr":
			payload = hufuPRDiscoveryFixture(item, wantCount, dual)
		case "verify-findings":
			var err error
			payload, err = hufuPRVerificationFixture(ctx, c, item)
			if err != nil {
				return nil, err
			}
		}
		report, err := json.Marshal(map[string]any{"status": "success", "summary": "Reviewed evidence", "structured_payload": payload})
		if err != nil {
			return nil, err
		}
		workReport := "fixture-report:" + base64.StdEncoding.EncodeToString(report)
		if item.ContractID == "analyze-pr" {
			workReport += "\n\n```hufu-declaration\n{\"report_status\":\"delivered\"}\n```"
		}
		return textAgentResult(workReport), nil
	}})

	reviewCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type dispatchResult struct {
		output string
		err    error
	}
	done := make(chan dispatchResult, 1)
	go func() {
		output, err := dispatch(reviewCtx, "analyze-pr", fetchIDs...)
		done <- dispatchResult{output, err}
	}()
	wantModels := []string{"ollama/primary"}
	if dual {
		wantModels = append(wantModels, "ollama/secondary")
	}
	var items []*TodoItem
	for range wantModels {
		select {
		case item := <-workers:
			items = append(items, item)
		case result := <-done:
			t.Fatalf("analyze-pr ended before both models started: %v (%s)", result.err, result.output)
		case <-reviewCtx.Done():
			result := <-done
			t.Fatalf("expected all discovery items to start, saw %d: %v (%s)", len(items), result.err, result.output)
		}
	}
	close(release)
	result := <-done
	if result.err != nil {
		t.Fatalf("analyze-pr: %v (%s)", result.err, result.output)
	}
	models := make([]string, 0, len(items))
	for _, item := range items {
		model := item.ExecutionTarget.String()
		models = append(models, model)
		if item.Agent != "reviewer" || item.WorksetBinding.WorksetID != items[0].WorksetBinding.WorksetID ||
			item.WorksetBinding.Inputs[0].ID != items[0].WorksetBinding.Inputs[0].ID {
			t.Fatalf("expected review items to share the same workset and evidence")
		}
	}
	slices.Sort(models)
	if dual {
		for _, label := range []string{"**Execution model**: ollama/primary", "**Execution model**: ollama/secondary", "primary report", "secondary report"} {
			if !strings.Contains(result.output, label) {
				t.Fatalf("analyze-pr did not return %q to the coordinator: %s", label, result.output)
			}
		}
		if !slices.Equal(models, wantModels) {
			t.Fatalf("workset models = %v, want %v", models, wantModels)
		}
	}
	close(collected)
	var collectorModels []string
	for model := range collected {
		collectorModels = append(collectorModels, model)
	}
	slices.Sort(collectorModels)
	if len(collectorModels) != len(wantModels) || (dual && !slices.Equal(collectorModels, []string{"primary", "secondary"})) {
		t.Fatalf("collector targets = %v", collectorModels)
	}
	for _, item := range items {
		verified := c.todoItemByID(item.ID)
		if verified.Status != TaskDone || !isVerifySuccess(verified.VerifyResult) || verified.TypedResult == nil || verified.TypedResult.StructuredPayload == nil {
			t.Fatalf("%s did not produce a verified structured report: %s (%s)", item.ExecutionTarget, verified.Status, verified.Detail)
		}
	}
	if acceptance, _ := c.runTeamAcceptance(ctx); acceptance == nil || acceptance.Passed {
		t.Fatalf("review bypassed finding completion: %+v", acceptance)
	}
	output, err := dispatch(ctx, "collect-finding-context", append(fetchIDs, taskIDs("analyze-pr")...)...)
	if err != nil || !strings.Contains(output, fmt.Sprintf(`"finding_count":%d`, wantCount)) {
		t.Fatalf("collect-finding-context: %v (%s)", err, output)
	}
	collectorIDs := taskIDs("collect-finding-context")
	if wantCount > 0 {
		if output, err := dispatch(ctx, "verify-findings", collectorIDs...); err != nil {
			t.Fatalf("verify-findings: %v (%s)", err, output)
		}
	}
	prerequisites := append(slices.Clone(collectorIDs), taskIDs("verify-findings")...)
	completionTask := TaskDef{Agent: "reviewer", ContractID: "finish-finding-review", Goal: "Verify completion", EvidenceFrom: prerequisites}
	reportTask := TaskDef{Agent: "reporter", ContractID: "deliver-pr-report", Goal: "Deliver the final report"}
	if action == "assess_readiness" {
		_, err := c.ExecuteTasks(ctx, []TaskDef{completionTask})
		if err == nil || !strings.Contains(err.Error(), `static workflow edge "deliver-pr-report" -> "finish-finding-review"`) {
			t.Fatalf("expected the static dependency to require a reporter in the batch, got %v", err)
		}
	}
	if output, err := c.ExecuteTasks(ctx, []TaskDef{completionTask, reportTask}); err != nil {
		t.Fatalf("complete report: %v (%s)", err, output)
	}
	reportID := taskIDs("deliver-pr-report")[0]
	completionID := taskIDs("finish-finding-review")[0]
	if actual := c.todoItemByID(reportID).DependsOn; !slices.Equal(actual, []string{completionID}) {
		t.Fatalf("final report does not depend on completion: %v", actual)
	}
	if actual := c.todoItemByID(completionID).EvidenceFrom; !slices.Equal(actual, prerequisites) {
		t.Fatalf("completion does not depend on accepted verification: %v", actual)
	}
	if action == "assess_readiness" {
		c.runOrchestratorOverride = func(context.Context, *agent.AgentDef, string) (string, []fantasy.StepResult, error) {
			return "READY TO MERGE", nil, nil
		}
		response, _ := c.ensureFinished(ctx, nil, "READY TO MERGE", nil)
		if result := c.LastRunResult(); result == nil || result.Outcome != RunOutcomeCompleted || result.Response != response {
			t.Fatalf("coordinator EOF did not accept the bound report: %+v, %s", result, response)
		}
	} else {
		finish, err := (&finishTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Input: `{"response":"The candidate about quotes is actionable. No other findings."}`})
		if err != nil || finish.IsError {
			t.Fatalf("finish: %v (%s)", err, finish.Content)
		}
	}
	final := c.LastRunResult().Response
	if strings.Contains(final, "No other findings") {
		t.Fatalf("finish accepted contradictory coordinator prose: %s", final)
	}
	switch wantCount {
	case 60:
		if len(prerequisites) != 16 || strings.Count(final, "Verification evidence") != 30 || strings.Count(final, "`sha256-") != 60 {
			t.Fatalf("maximum review lost accepted findings: %d sources, %d findings", len(prerequisites), strings.Count(final, "`sha256-"))
		}
	case 9:
		actionable, _, found := strings.Cut(final, "## 低優先觀察")
		beforeTimeout, afterTimeout, hasTimeout := strings.Cut(actionable, "- **子程序缺少逾時**")
		timeout, _, _ := strings.Cut(afterTimeout, "\n- **")
		if !found || !hasTimeout || strings.Contains(beforeTimeout, "缺少逾時") || strings.Count(actionable, "- **") != 2 ||
			!strings.Contains(actionable, "## 值得修正的問題") || !strings.Contains(actionable, "**子程序清理失敗**") ||
			strings.Contains(actionable, "Subprocess can run") || strings.Contains(actionable, "Every subprocess hangs") ||
			!strings.Contains(timeout, "ollama/primary") || !strings.Contains(timeout, "ollama/secondary") ||
			strings.Count(timeout, "`sha256-") != 2 || strings.Count(actionable, "`sha256-") != 3 ||
			!strings.Contains(timeout, "觸發條件") || !strings.Contains(timeout, "影響") ||
			strings.Contains(final, "Actionable findings") {
			t.Fatalf("localized report did not combine and attribute the supported defect while retaining the distinct one: %s", final)
		}
	case 6, 7:
		actionable, remaining, found := strings.Cut(final, "## Low-priority observations")
		wantRefuted := 1
		if dual {
			wantRefuted++
		}
		if !found || !strings.Contains(actionable, "Subprocess lacks a timeout") ||
			!strings.Contains(actionable, "child process never exits") ||
			!strings.Contains(actionable, "review worker waits indefinitely") ||
			strings.Contains(actionable, "Empty quote may match") ||
			strings.Contains(actionable, "Pre-existing issue") || strings.Contains(actionable, "Contradictory anchor") ||
			!strings.Contains(remaining, "` old guard.go ` (old)") ||
			!strings.Contains(remaining, "## Inconclusive candidates") ||
			!strings.Contains(remaining, "## Refuted candidates") || strings.Count(remaining, "Empty quote may match") != wantRefuted ||
			!strings.Contains(remaining, "Pre-existing issue") || !strings.Contains(remaining, "Contradictory anchor") {
			t.Fatalf("finish lost accepted dispositions: %s", final)
		}
	default:
		if action == "review" && !strings.Contains(final, "No actionable findings confirmed.") {
			t.Fatalf("empty review lost its outcome: %s", final)
		}
		if action == "assess_readiness" && (!strings.Contains(final, "**undetermined**") ||
			!strings.Contains(final, "thread_coverage_complete") || !strings.Contains(final, "審查討論串涵蓋不完整（筆數上限） · 100") ||
			!strings.Contains(final, "GitHub 未回傳檢查結果") || strings.Contains(final, "GitHub review-thread coverage is incomplete") ||
			strings.Contains(final, "READY TO MERGE")) {
			t.Fatalf("readiness report accepted contradictory reviewer prose: %s", final)
		}
		if action == "summarize" && (!strings.Contains(final, " report") || strings.Contains(final, "Actionable findings")) {
			t.Fatalf("summary lost its outcome: %s", final)
		}
	}
	acceptance, err := c.runTeamAcceptance(ctx)
	if err != nil || acceptance == nil || !acceptance.Passed {
		t.Fatalf("dual review did not satisfy blocking acceptance: %+v (%v)", acceptance, err)
	}
	calls, err := os.ReadFile(logPath)
	wantPatches := 0
	if action == "review" {
		wantPatches = 1
	}
	if err != nil || strings.Count(string(calls), "/pulls/62/files") != wantPatches {
		t.Fatalf("expected %d GitHub patch collections: %s (%v)", wantPatches, calls, err)
	}
	wantReads := 0
	switch wantCount {
	case 60:
		wantReads = 1
	case 6, 7, 9:
		wantReads = 4
	}
	if got := strings.Count(string(calls), "/contents/"); got != wantReads {
		t.Fatalf("got %d context lookups, want %d: %s", got, wantReads, calls)
	}
	if wantCount == 7 {
		assertHufuPRReportRecovery(t, c, completionID, reportID)
	}

}

func assertHufuPRReportRecovery(t *testing.T, c *Coordinator, completionID, reportID string) {
	t.Helper()
	source, err := ReadResumeSource(c.session.Workspace, "", "")
	if err != nil {
		t.Fatal(err)
	}
	const schema = "schemas/finding-verification-v1.json"
	current := c.session.ResultContracts[schema]
	document := strings.Replace(string(current.CanonicalSchema), `"type":"object"`, `"type":"object","description":"Updated verification contract"`, 1)
	revised, err := CompileResultContractDocument(schema, []byte(document))
	if err != nil {
		t.Fatal(err)
	}
	if revised.SchemaSHA256 == current.SchemaSHA256 {
		t.Fatal("fixture did not change the verification contract")
	}
	c.session.ResultContracts[schema] = revised
	for i := range c.session.ContractTasks {
		task := &c.session.ContractTasks[i]
		if task.ID == "verify-findings" {
			ref := revised.ref(true)
			task.ResultContract = &ref
		}
	}
	plan, err := c.AssessContractRecovery(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	pending := map[string]bool{completionID: true, reportID: true}
	for _, task := range plan.Tasks {
		if pending[task.ID] && task.Action == "retry" {
			delete(pending, task.ID)
		}
	}
	if len(pending) != 0 {
		t.Fatalf("recovery kept reports derived from superseded verification results: %v", pending)
	}
}

func hufuPRDiscoveryFixture(item *TodoItem, wantCount int, dual bool) map[string]any {
	model := strings.TrimPrefix(item.ExecutionTarget.String(), "ollama/")
	findings := []map[string]any{}
	if wantCount > 0 {
		add := func(path, claim string) map[string]any {
			finding := map[string]any{"path": path, "line": json.Number("1.0"), "side": "new", "severity": "warning", "summary": claim, "detail": claim,
				"evidence": []string{item.WorksetBinding.Inputs[0].ID}}
			findings = append(findings, finding)
			return finding
		}
		if wantCount == 60 {
			for index := range 30 {
				add("source.go", fmt.Sprintf("Subprocess can run without a timeout (%d)", index+1))
			}
			return map[string]any{"report": model + " report", "findings": findings, "limitations": []string{}}
		}
		add("source.go", "Empty quote may match")["context"] = []map[string]any{{"path": "old guard.go", "side": "old", "match": `quote != ""`}}
		if !dual || model == "primary" {
			add("source.go", "Subprocess can run without a timeout")
			deleted := add("old guard.go", "Low-impact follow-up")
			delete(deleted, "line")
			deleted["side"] = "old"
			deleted["context"] = []map[string]any{{"path": "old guard.go", "side": "old", "line": json.Number("1e0")}}
			add("missing.go", "Caller impact unknown")
			add("source.go", "Pre-existing issue")["line"] = json.Number("2")
			add("mismatch.go", "Contradictory anchor")
		}
		if wantCount == 9 && model == "secondary" {
			add("source.go", "Every subprocess hangs")
			add("source.go", "Cleanup error")
		}
	}
	report := map[string]any{"report": model + " report", "findings": findings, "limitations": []string{}}
	if item.WorksetBinding.Bindings["report_language"] == "zh-Hant" {
		report["labels"] = map[string]string{
			"head": "審查版本", "base": "基礎版本", "old": "舊版", "source_paths": "來源路徑",
			"actionable": "值得修正的問題", "no_actionable": "未確認需要修正的問題。",
			"low_priority": "低優先觀察", "inconclusive": "證據不足的候選問題", "refuted": "已排除的候選問題",
			"limitations": "證據限制", "trigger": "觸發條件", "impact": "影響", "evidence": "驗證證據", "readiness": "GitHub 合併就緒判定",
		}
	}
	if item.WorksetBinding.Bindings["pr_action"] == "assess_readiness" {
		report["report"] = "READY TO MERGE"
		report["gap_labels"] = map[string]string{"thread_coverage": "審查討論串涵蓋不完整（筆數上限）", "no_checks": "GitHub 未回傳檢查結果"}
	}
	return report
}

func hufuPRVerificationFixture(ctx context.Context, c *Coordinator, item *TodoItem) (map[string]any, error) {
	var decisions []map[string]any
	for _, ref := range item.WorksetBinding.Inputs {
		reader, err := c.openArtifactRef(ctx, ref.ID)
		if err != nil {
			return nil, err
		}
		var contents struct {
			Candidate struct {
				ID      string `json:"id"`
				Finding struct {
					Summary string `json:"summary"`
				} `json:"finding"`
			} `json:"candidate"`
			Change struct {
				Status string `json:"status"`
				Patch  string `json:"patch"`
				Gap    string `json:"gap"`
			} `json:"change"`
			Excerpts []struct {
				SHA  string `json:"sha"`
				Text string `json:"text"`
				Gap  string `json:"gap"`
			} `json:"excerpts"`
		}
		err = json.NewDecoder(reader).Decode(&contents)
		_ = reader.Close()
		if err != nil {
			return nil, err
		}
		disposition, reason := "inconclusive", "The pinned file was unavailable"
		summary := contents.Candidate.Finding.Summary
		decision := map[string]any{"id": contents.Candidate.ID, "evidence": []string{ref.ID}}
		switch {
		case summary == "Empty quote may match":
			if len(contents.Excerpts) != 2 || contents.Excerpts[1].SHA != strings.Repeat("c", 40) || !strings.Contains(contents.Excerpts[1].Text, `quote != ""`) {
				return nil, fmt.Errorf("missing counterevidence for the empty-quote candidate: %+v", contents.Excerpts)
			}
			disposition, reason = "refuted", "The runtime guard rejects empty quotes"
		case strings.HasPrefix(summary, "Subprocess can run without a timeout") || summary == "Every subprocess hangs":
			if len(contents.Excerpts) == 0 || !strings.Contains(contents.Excerpts[0].Text, "subprocess()") ||
				!strings.Contains(contents.Change.Patch, "+subprocess()") || contents.Change.Gap != "" {
				return nil, fmt.Errorf("missing source for the timeout candidate: %+v", contents.Excerpts)
			}
			disposition, reason = "actionable", "The subprocess invocation has no timeout"
			decision["title"] = "Subprocess lacks a timeout" + strings.TrimPrefix(summary, "Subprocess can run without a timeout")
			decision["trigger"] = "The child process never exits"
			decision["impact"] = "The review worker waits indefinitely"
			if item.WorksetBinding.Bindings["report_language"] == "zh-Hant" {
				reason = "呼叫沒有附加逾時設定"
				decision["title"] = "子程序缺少逾時"
				decision["trigger"] = "子程序未自行結束"
				decision["impact"] = "審查工作會一直等待"
			}
		case summary == "Cleanup error":
			disposition, reason = "actionable", "清理程序沒有檢查錯誤"
			decision["title"], decision["trigger"], decision["impact"] = "子程序清理失敗", "清理程序傳回錯誤", "程序資源未釋放"
		case summary == "Low-impact follow-up":
			if len(contents.Excerpts) != 2 || contents.Excerpts[0].SHA != strings.Repeat("c", 40) || contents.Excerpts[1].Text == "" ||
				contents.Change.Status != "removed" || !strings.Contains(contents.Change.Patch, "-if quote") {
				return nil, fmt.Errorf("deleted file was not read at the merge base: %+v", contents.Excerpts)
			}
			disposition, reason = "low_priority", "The observation has limited scope"
		case summary == "Pre-existing issue" || summary == "Contradictory anchor":
			if len(contents.Excerpts) == 0 || contents.Excerpts[0].Gap != "" || contents.Change.Gap == "" {
				return nil, fmt.Errorf("readable source passed without matching PR change evidence: %+v", contents)
			}
			reason = contents.Change.Gap
		default:
			if len(contents.Excerpts) == 0 || contents.Excerpts[0].Gap == "" {
				return nil, fmt.Errorf("missing explicit source gap: %+v", contents.Excerpts)
			}
		}
		decision["disposition"], decision["reason"] = disposition, reason
		decisions = append(decisions, decision)
	}
	return map[string]any{"decisions": decisions}, nil
}
