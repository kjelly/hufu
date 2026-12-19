package team

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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

// Two full verification batches are enough to check that the report merges
// findings across batches. The localized nine-candidate case covers a partial
// third batch, and the opt-in run exercises the full fifteen batches.
const (
	ordinaryBatchCandidates = 8
	fullBatchCandidates     = 60
)

func testHufuPRScaleCandidates() int {
	if os.Getenv("HUFU_FULL_SCALE_PR_REVIEW") == "1" {
		return fullBatchCandidates
	}
	return ordinaryBatchCandidates
}

func TestHufuPRFindingReview(t *testing.T) {
	scaleCount := testHufuPRScaleCandidates()
	for _, tc := range []struct {
		name, action string
		dual         bool
		candidates   int
	}{
		{"readiness uses the observed verdict", "assess_readiness", false, 0},
		{"dual review without findings", "review", true, 0},
		{"dual review with verified and inconclusive findings", "review", true, 7},
		{"localized dual review with shared and distinct defects", "review", true, 9},
		{"dual review across verification batches", "review", true, scaleCount},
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
	for _, task := range session.ContractTasks {
		switch task.ID {
		case "collect-finding-context":
			if task.Execution.MaxEvidenceSources < 33 {
				t.Fatalf("collect-finding-context max-evidence-sources = %d, want >= 33", task.Execution.MaxEvidenceSources)
			}
		case "finish-finding-review":
			if task.Execution.MaxEvidenceSources < 16 {
				t.Fatalf("finish-finding-review max-evidence-sources = %d, want >= 16", task.Execution.MaxEvidenceSources)
			}
		}
	}
	session.Workspace = t.TempDir()
	if err := session.SetCompatibilityWorkspaceScope(checkout); err != nil {
		t.Fatal(err)
	}
	session.Config.MaxCoordinatorTurns = 1
	session.Config.WorkerModel = "ollama/primary"
	session.Config.CoordinatorModel = "ollama/primary"
	session.Config.Generation.ContextWindow = 131072
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		t.Errorf("unexpected auxiliary model request: %s", r.URL.Path)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)

	modelsInPolicy := []config.ModelEntry{{ID: "ollama/primary"}, {ID: "ollama/secondary"}, {ID: "ollama/verifier"}}
	var assignments []RunInputAssignment
	prompt := "Review kjelly/hufu#62"
	if !localized {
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
	c, err := NewCoordinator(session, server.URL+"/v1", "", nil, modelsInPolicy, RoleModels{}, session.Config.MaxConcurrent, false, false, false, nil, nil, nil, false, "", true, false, nil, false, false, WithRunInputModelAssignments(assignments))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.providerBoundaryStart = func(context.Context, string) error { return nil }
	c.SetRunInputInvocationDir(checkout)
	if localized {
		prompt = "請用繁體中文審查 kjelly/hufu#62"
		if action == "assess_readiness" {
			prompt = "請用繁體中文評估 kjelly/hufu#62 是否可合併"
		}
		c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
			if request.InputName == "pr.target-language" {
				return json.RawMessage(`"zh-Hant"`), nil
			}
			return fmt.Appendf(nil, `{"action":%q,"repository":"kjelly/hufu","number":62}`, action), nil
		}))
	} else {
		c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
			if request.InputName == "pr.target-language" {
				return json.RawMessage(`"en"`), nil
			}
			return nil, fmt.Errorf("unexpected semantic request for %s", request.InputName)
		}))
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
		if id == "integrate-pr" || id == "integrate-followup" {
			agent = "integrator"
		}
		if id == "verify-findings" || strings.HasPrefix(id, "recheck-") {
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
		var artifactText strings.Builder
		if item.WorksetBinding != nil {
			for i, ref := range item.WorksetBinding.Inputs {
				read, err := view.Run(ctx, fantasy.ToolCall{ID: fmt.Sprint("read-", i), Name: "view_artifact", Input: fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, ref.ID)})
				if err != nil || read.IsError {
					return nil, fmt.Errorf("read PR artifact: %s (%v)", read.Content, err)
				}
				artifactText.WriteString(read.Content)
			}
		}
		if localized && item.ContractID == "analyze-pr" && !strings.Contains(artifactText.String(), "Response language: zh-Hant") {
			return nil, fmt.Errorf("response language was lost before %s: %s", item.ContractID, artifactText.String())
		}
		if localized && item.ContractID == "verify-findings" && item.WorksetBinding != nil &&
			(item.WorksetBinding.Bindings["report_language"] != "zh-Hant" || !strings.Contains(item.Desc, "zh-Hant")) {
			return nil, fmt.Errorf("report language was lost before %s: %s", item.ContractID, item.Desc)
		}
		payload := map[string]any{}
		switch item.ContractID {
		case "analyze-pr":
			payload = hufuPRDiscoveryFixture(item, wantCount, dual, localized)
			payload["context_status"] = "sufficient"
			payload["requests"] = []any{}
			if wantCount == 6 {
				payload["findings"] = []any{}
				payload["context_status"] = "insufficient"
				payload["requests"] = []map[string]any{{"path": "source.go", "side": "new", "match": "subprocess()"}}
			}
		case "integrate-pr":
			if dual {
				if !strings.Contains(artifactText.String(), `"claims":`) {
					return nil, fmt.Errorf("missing candidates for semantic comparison")
				}
				payload = hufuPRDiscoveryFixture(item, 0, false, false)
				if wantCount == 7 {
					id := taskIDs("analyze-pr")[0] + "/0"
					payload["findings"] = []map[string]any{{"path": "source.go", "line": 1, "side": "new", "severity": "warning", "summary": "An empty quote can match", "detail": "Empty quote may match", "evidence": []string{item.WorksetBinding.Inputs[0].ID}}}
					payload["candidate_duplicates"] = []map[string]string{{"candidate": "new/0", "same_as": id}}
				}
				break
			}
			if !strings.Contains(artifactText.String(), "subprocess()") || !strings.Contains(artifactText.String(), " report") {
				return nil, fmt.Errorf("missing discovery source or report")
			}
			payload = hufuPRDiscoveryFixture(item, 0, false, false)
			payload["requests"] = []map[string]any{{"path": "source.go", "side": "new", "line": 2, "question": "Is cleanup preserved?"}}
		case "integrate-followup":
			if !strings.Contains(artifactText.String(), "Is cleanup preserved?") || !strings.Contains(artifactText.String(), "preserve()") || !strings.Contains(artifactText.String(), `"followup":true`) {
				return nil, fmt.Errorf("missing supplemental source")
			}
			payload = hufuPRDiscoveryFixture(item, 6, false, false)
		case "verify-findings", "recheck-1", "recheck-2":
			if dual && wantCount > 0 && item.ExecutionTarget.String() != "ollama/verifier" {
				return nil, fmt.Errorf("verify-findings used target %s, want ollama/verifier", item.ExecutionTarget.String())
			}
			var err error
			payload, err = hufuPRVerificationFixture(ctx, c, item, wantCount == 7)
			if err != nil {
				return nil, err
			}
		}
		report, err := json.Marshal(map[string]any{"status": "success", "summary": "Reviewed evidence", "structured_payload": payload})
		if err != nil {
			return nil, err
		}
		submit := c.gatePolicyTools([]fantasy.AgentTool{&submitResultTool{coordinator: c, todoID: id}})[0]
		if item.ContractID == "integrate-pr" || item.ContractID == "integrate-followup" {
			prompt := c.session.Agents["integrator"].System
			_, rest, _ := strings.Cut(prompt, "```json")
			example, _, closed := strings.Cut(rest, "```")
			if !closed || validateToolArguments(example, submit.Info()) != nil {
				return nil, fmt.Errorf("integrator example violates %s submission contract", item.ContractID)
			}
			contract := c.session.ResultContracts["schemas/integration-v1.json"]
			checkReport := func(size int) error {
				raw := fmt.Sprintf(`{"report":"%s","findings":[],"limitations":[]}`, strings.Repeat("x", size))
				return contract.ValidateStructuredPayload([]byte(raw))
			}
			if !strings.Contains(prompt, "4000 characters") || checkReport(4000) != nil || checkReport(4815) == nil {
				return nil, fmt.Errorf("%s must advertise and enforce the integration report limit", item.ContractID)
			}
			misplaced := strings.Replace(example, `"structured_payload": {`, `"findings": [], "structured_payload": {`, 1)
			if validateToolArguments(misplaced, submit.Info()) == nil {
				return nil, fmt.Errorf("%s accepted findings outside structured_payload", item.ContractID)
			}
		}
		res, err := submit.Run(ctx, fantasy.ToolCall{ID: "submit-" + id, Name: submitResultToolName, Input: string(report)})
		if err != nil || res.IsError {
			return nil, fmt.Errorf("submit %s result: %s (%v)", item.ContractID, res.Content, err)
		}
		return reviewTurn("", reviewStep("", fantasy.FinishReasonToolCalls)), nil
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
		if !strings.Contains(result.output, "Accepted workset result stored for the final report.") {
			t.Fatalf("analyze-pr did not store the workset result: %s", result.output)
		}
		if !slices.Equal(models, wantModels) {
			t.Fatalf("workset models = %v, want %v", models, wantModels)
		}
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
	if output, err := dispatch(ctx, "prepare-discovery"); err != nil {
		t.Fatalf("prepare discovery: %v %s", err, output)
	}
	steps := []string{"prepare-followup"}
	if dual && wantCount > 0 {
		steps = []string{"integrate-pr", "prepare-followup"}
	}
	if wantCount == 6 {
		steps = []string{"integrate-pr", "prepare-followup", "integrate-followup"}
	}
	for _, step := range steps {
		if output, err := dispatch(ctx, step); err != nil {
			t.Fatalf("%s: %v %s", step, err, output)
		}
	}
	output, err := dispatch(ctx, "collect-finding-context")
	if err != nil || !strings.Contains(output, fmt.Sprintf(`"finding_count":%d`, wantCount)) {
		t.Fatalf("collect-finding-context: %v (%s)", err, output)
	}
	collectorIDs := taskIDs("collect-finding-context")
	if wantCount > 0 {
		if output, err := dispatch(ctx, "finish-finding-review"); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("finish without required verification batches: %v (%s)", err, output)
		}
		if len(taskIDs("finish-finding-review")) != 0 {
			t.Fatal("finish started before the required batches were available")
		}
		if output, err := dispatch(ctx, "verify-findings"); err != nil {
			t.Fatalf("verify-findings: %v (%s)", err, output)
		}
		if wantCount == 7 {
			for _, contract := range []string{"collect-more-1", "recheck-1", "collect-more-2", "recheck-2"} {
				if output, err := dispatch(ctx, contract); err != nil {
					t.Fatalf("%s: %v (%s)", contract, err, output)
				}
				if len(taskIDs(contract)) != 1 {
					t.Fatalf("unexpected follow-up fanout for %s", contract)
				}
			}
			ids := taskIDs("verify-findings")
			first, second := c.todoItemByID(ids[0]), c.todoItemByID(ids[1])
			checkWorkset := func(sources ...*TodoItem) error {
				return c.validateContractWorksetSources(ctx, c.inventoryContract("verify-findings"), sources)
			}
			foreign := *second
			binding := *second.WorksetBinding
			binding.WorksetID = "foreign"
			foreign.WorksetBinding = &binding
			for name, sources := range map[string][]*TodoItem{
				"missing":   {first},
				"duplicate": {first, first},
				"foreign":   {first, &foreign},
			} {
				if err := checkWorkset(sources...); err == nil {
					t.Errorf("%s batch passed workset validation", name)
				}
			}
			stale := *first
			stale.RunInputSnapshotHash = "stale"
			if _, err := c.contractSourceFingerprint(ctx, &stale, nil); err == nil {
				t.Error("stale batch receipt passed source validation")
			}
		}
	}
	if wantCount != 7 {
		for _, id := range []string{"collect-more-1", "collect-more-2"} {
			if output, err := dispatch(ctx, id); err != nil {
				t.Fatalf("%s: %v (%s)", id, err, output)
			}
		}
	}
	if action == "review" && wantCount == 0 {
		if _, err := dispatch(ctx, "publish-pr-review"); err == nil || !strings.Contains(err.Error(), "finish-finding-review") {
			t.Fatalf("early publication did not identify the missing report: %v", err)
		}
		if len(taskIDs("publish-pr-review")) != 0 {
			t.Fatal("early publication created a task")
		}
	}
	prerequisites := append(slices.Clone(collectorIDs), taskIDs("verify-findings")...)
	for _, id := range []string{"collect-more-1", "recheck-1", "collect-more-2", "recheck-2"} {
		prerequisites = append(prerequisites, taskIDs(id)...)
	}
	// A model-supplied source list, even the correct one, cannot override the
	// runtime binding.
	if _, err := dispatch(ctx, "finish-finding-review", prerequisites...); err == nil || !strings.Contains(err.Error(), "owns evidence_from") {
		t.Fatalf("finish-finding-review accepted model evidence_from: %v", err)
	}
	if output, err := dispatch(ctx, "finish-finding-review"); err != nil {
		t.Fatalf("finish-finding-review: %v (%s)", err, output)
	}
	completionID := taskIDs("finish-finding-review")[0]
	if actual := c.todoItemByID(completionID).EvidenceFrom; !slices.Equal(actual, prerequisites) {
		t.Fatalf("completion does not depend on accepted verification: %v", actual)
	}
	if wantCount == 7 {
		saved, err := ReadResumeSource(c.session.Workspace, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range append(slices.Clone(prerequisites), completionID) {
			index := slices.IndexFunc(saved.Session.Tasks, func(task *TodoItem) bool { return task.ID == id })
			if index < 0 {
				t.Fatalf("task %s is missing from the persisted workflow", id)
			}
			savedItem, original := saved.Session.Tasks[index], c.todoItemByID(id)
			if !sameCanonicalEvidence(savedItem.ExecutionReceipt, original.ExecutionReceipt) ||
				!sameCanonicalEvidence(savedItem.ExecutionReceipts, original.ExecutionReceipts) {
				t.Fatalf("task %s lost its original canonical receipts", id)
			}
			if !reflect.DeepEqual(savedItem.EvidenceInventoryBinding, original.EvidenceInventoryBinding) ||
				!slices.Equal(savedItem.EvidenceFrom, original.EvidenceFrom) {
				t.Fatalf("task %s lost its persisted evidence binding", id)
			}
		}
		if err := c.validateInventoryOccurrences(ctx, saved.Session.Tasks); err != nil {
			t.Fatalf("reopened multi-batch binding failed validation: %v", err)
		}
		savedFinish := slices.IndexFunc(saved.Session.Tasks, func(task *TodoItem) bool { return task.ID == completionID })
		drifted := cloneTodoItem(saved.Session.Tasks[savedFinish])
		drifted.EvidenceFrom = drifted.EvidenceFrom[:len(drifted.EvidenceFrom)-1]
		if err := c.validateInventoryOccurrence(ctx, drifted, newInventoryReplayValidation()); err == nil {
			t.Fatal("replay accepted a truncated source binding")
		}
		assertHufuPRReportRecovery(t, c, server.URL, modelsInPolicy, completionID)
	}
	if action == "review" && dual && wantCount == 0 {
		// Inject a phase rejection after the report is durable. No second
		// GitHub call or repeated report dispatch should be needed to repair it.
		before, err := ReadResumeSource(c.session.Workspace, "", "")
		if err != nil {
			t.Fatal(err)
		}
		delegate := func(contract string, evidence ...string) fantasy.ToolResponse {
			t.Helper()
			input, err := json.Marshal(map[string]any{"tasks": []map[string]any{{
				"agent": "reviewer", "goal": "close out review", "contract_id": contract, "evidence_from": evidence,
			}}})
			if err != nil {
				t.Fatal(err)
			}
			response, err := (&runAgentsTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Input: string(input)})
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
		rejected := delegate("verify-pr-publication")
		if !rejected.IsError || !strings.Contains(rejected.Content, coordinatorPolicyRepairPrefix) ||
			!strings.Contains(rejected.Content, completionID+`: agent="reviewer" contract_id="finish-finding-review"`) {
			t.Fatalf("phase rejection did not supply the completed report's task ID: %s", rejected.Content)
		}
		if repair := delegate("publish-pr-review"); repair.IsError {
			t.Fatalf("read-only closeout repair: %s", repair.Content)
		}
		if verified := delegate("verify-pr-publication"); verified.IsError {
			t.Fatalf("read-only publication verification: %s", verified.Content)
		}
		if got := c.Metrics(); got.CoordinatorPolicyRepairsAttempted != 1 || got.CoordinatorPolicyRepairsSucceeded != 1 {
			t.Fatalf("read-only closeout did not complete in one repair: %+v", got)
		}
		events, err := c.EventStore().ReadEvents()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(events, func(event RunEvent) bool {
			var rejection CoordinatorDelegationRejection
			return event.Type == string(EventPolicyDecision) && event.RunID == c.executionRunID &&
				json.Unmarshal(event.Payload, &rejection) == nil && rejection.ReasonCode == "coordinator_delegation_rejected" &&
				strings.Contains(rejected.Content, rejection.Reason) && strings.Contains(rejection.Reason, "bound to VERIFY") &&
				strings.Contains(rejection.Arguments, `contract_id="verify-pr-publication"`) && !strings.Contains(rejection.Arguments, "close out review")
		}) {
			t.Fatalf("the first dispatch rejection was not saved with its reason and routing arguments: %s", rejected.Content)
		}
		persisted, err := ReadResumeSource(c.session.Workspace, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range before.Session.Tasks {
			saved := slices.IndexFunc(persisted.Session.Tasks, func(task *TodoItem) bool { return task.ID == item.ID })
			if saved < 0 || persisted.Session.Tasks[saved].Output != item.Output ||
				!reflect.DeepEqual(persisted.Session.Tasks[saved].TypedResult, item.TypedResult) {
				t.Fatalf("closeout repair changed prior task output, result, or receipts for %s", item.ID)
			}
		}
	} else {
		for _, stage := range []string{"publish-pr-review", "verify-pr-publication"} {
			if output, err := dispatch(ctx, stage); err != nil {
				t.Fatalf("%s: %v (%s)", stage, err, output)
			}
		}
	}
	publications := taskIDs("publish-pr-review")
	if len(publications) != 1 || !slices.Equal(c.todoItemByID(publications[0]).EvidenceFrom, []string{completionID}) {
		t.Fatalf("publication must bind exactly the accepted report: %v", publications)
	}
	if action == "assess_readiness" {
		c.runOrchestratorOverride = func(context.Context, *agent.AgentDef, string) (string, []fantasy.StepResult, error) {
			return "READY TO MERGE", nil, nil
		}
		response, _, err := c.ensureFinished(ctx, nil, "READY TO MERGE", nil)
		if err != nil {
			t.Fatalf("ensureFinished error: %v", err)
		}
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
	case ordinaryBatchCandidates, fullBatchCandidates:
		wantBatches := wantCount / 4
		wantRows := wantCount / 2
		if len(prerequisites) != 3+wantBatches || strings.Count(final, "Verification evidence") != wantRows || strings.Count(final, "`sha256-") != wantCount {
			t.Fatalf("batch review lost accepted findings: %d sources, %d findings, %d evidence", len(prerequisites), strings.Count(final, "Verification evidence"), strings.Count(final, "`sha256-"))
		}
	case 9:
		if got := len(taskIDs("verify-findings")); got != 3 {
			t.Fatalf("localized verification batches = %d, want 3", got)
		}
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
		if !found || !strings.Contains(actionable, "Subprocess lacks a timeout") ||
			!strings.Contains(actionable, "child process never exits") ||
			!strings.Contains(actionable, "review worker waits indefinitely") ||
			strings.Contains(actionable, "Empty quote may match") ||
			strings.Contains(actionable, "Pre-existing issue") || strings.Contains(actionable, "Contradictory anchor") ||
			!strings.Contains(remaining, "` old guard.go ` (old)") ||
			!strings.Contains(remaining, "Inconclusive candidates: 3") ||
			!strings.Contains(remaining, "Refuted candidates:") ||
			!strings.Contains(remaining, "hufu results report --team hufu-pr") ||
			strings.Contains(remaining, "Empty quote may match") ||
			strings.Contains(remaining, "Pre-existing issue") || strings.Contains(remaining, "Contradictory anchor") ||
			strings.Contains(final, "<details>") {
			t.Fatalf("finish lost accepted dispositions or leaked unconfirmed details: %s", final)
		}
		completion, _ := c.todoItemByID(completionID).TypedResult.RuntimeOutputs["review_completion"].(map[string]any)
		detail, _ := completion["detail_report"].(string)
		wantRefuted := 1
		if dual {
			wantRefuted++
		}
		if !strings.Contains(detail, "Subprocess lacks a timeout") ||
			!strings.Contains(detail, "` old guard.go ` (old)") ||
			!strings.Contains(detail, "### Inconclusive candidates (3)") ||
			!strings.Contains(detail, "### Refuted candidates") ||
			strings.Count(detail, "Empty quote may match") != wantRefuted ||
			!strings.Contains(detail, "Pre-existing issue") || !strings.Contains(detail, "Contradictory anchor") {
			t.Fatalf("detail report lost accepted dispositions: %s", detail)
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
	assertPRPublicationCalls(t, logPath, false)
	wantReads := 0
	switch wantCount {
	case ordinaryBatchCandidates, fullBatchCandidates:
		wantReads = 1
	case 6:
		wantReads = 4 // reuse both pinned source.go lines from the first discovery lookup
	case 9:
		wantReads = 4
	case 7:
		wantReads = 6
	}
	if got := strings.Count(string(calls), "/contents/"); got != wantReads {
		t.Fatalf("got %d context lookups, want %d: %s", got, wantReads, calls)
	}
}

func assertHufuPRReportRecovery(t *testing.T, c *Coordinator, providerURL string, models []config.ModelEntry, completionID string) {
	t.Helper()
	source, err := ReadResumeSource(c.session.Workspace, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cloned := cloneSession(c.session, c.session.Workspace)
	const schema = "schemas/finding-verification-v1.json"
	current := cloned.ResultContracts[schema]
	document := strings.Replace(string(current.CanonicalSchema), `"type":"object"`, `"type":"object","description":"Updated verification contract"`, 1)
	revised, err := CompileResultContractDocument(schema, []byte(document))
	if err != nil {
		t.Fatal(err)
	}
	if revised.SchemaSHA256 == current.SchemaSHA256 {
		t.Fatal("fixture did not change the verification contract")
	}
	cloned.ResultContracts = maps.Clone(cloned.ResultContracts)
	cloned.ResultContracts[schema] = revised
	cloned.ContractTasks = slices.Clone(cloned.ContractTasks)
	for i := range cloned.ContractTasks {
		task := &cloned.ContractTasks[i]
		if task.ID == "recheck-2" {
			ref := revised.ref(true)
			task.ResultContract = &ref
		}
	}
	rc, err := NewCoordinator(cloned, providerURL+"/v1", "", nil, models, RoleModels{}, cloned.Config.MaxConcurrent, false, false, false, nil, nil, nil, false, "", true, false, nil, false, false, WithRunInputModelAssignments(c.runInputAssignments))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	plan, err := rc.AssessContractRecovery(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	pending := map[string]bool{completionID: true}
	for _, task := range plan.Tasks {
		if pending[task.ID] && task.Action == "retry" {
			delete(pending, task.ID)
		}
	}
	if len(pending) != 0 {
		t.Fatalf("recovery kept reports derived from superseded verification results: %v", pending)
	}
}

func hufuPRVerificationFixture(ctx context.Context, c *Coordinator, item *TodoItem, followup bool) (map[string]any, error) {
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
			if followup {
				switch item.ContractID {
				case "verify-findings":
					decision["requests"] = []map[string]any{{"path": "source.go", "side": "new", "match": "subprocess()"}}
					reason = "Check the caller"
				case "recheck-1":
					if len(contents.Excerpts) != 3 || !strings.Contains(contents.Excerpts[2].Text, "subprocess()") {
						return nil, fmt.Errorf("first follow-up missing caller")
					}
					decision["requests"] = []map[string]any{{"path": "source.go", "side": "new", "line": 2}}
					reason = "Check the producer"
				case "recheck-2":
					if len(contents.Excerpts) != 4 || !strings.Contains(contents.Excerpts[3].Text, "preserve()") {
						return nil, fmt.Errorf("second follow-up missing producer")
					}
				}
				if item.ContractID != "recheck-2" {
					break
				}
			}
			if len(contents.Excerpts) < 2 || contents.Excerpts[0].SHA != strings.Repeat("c", 40) || contents.Excerpts[1].Text == "" ||
				contents.Change.Status != "removed" || !strings.Contains(contents.Change.Patch, "-if quote") {
				return nil, fmt.Errorf("deleted file was not read at the merge base: %+v", contents.Excerpts)
			}
			disposition, reason = "low_priority", "The observation has limited scope"
			decision["trigger"], decision["impact"] = "Caller uses the removed fallback", "A redundant lookup is performed"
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
