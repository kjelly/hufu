package team

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

	"charm.land/fantasy"
)

// TestHufuPRMissingGapLabelsFieldRepair covers issue #199 / #187 task 3:
// a non-English review that omits required gap_labels alongside a mismatched
// /status must surface /structured_payload/gap_labels for field-specific
// repair, reject a /status-only edit, and preserve judgments, receipts, no
// repeated work, no unresolved tasks, and publication off once repaired.
func TestHufuPRMissingGapLabelsFieldRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const glm = "glm-5.3-flash:cloud"
	const preservedReport = "已審查可取得的修補內容，未發現需處理的問題。"
	const preservedLimitation = "呼叫端不在此修補內，無法確認空值處理。"
	const translatedGapLabel = "GitHub 省略修補檔"

	zhLabels := map[string]string{
		"head": "審查版本", "base": "基礎版本", "old": "舊版", "source_paths": "來源路徑",
		"actionable": "值得修正的問題", "no_actionable": "未確認需要修正的問題。",
		"low_priority": "低優先觀察", "inconclusive": "證據不足的候選問題", "refuted": "已排除的候選問題",
		"limitations": "證據限制", "trigger": "觸發條件", "impact": "影響", "evidence": "驗證證據", "readiness": "GitHub 合併就緒判定",
	}
	labelsJSON, err := json.Marshal(zhLabels)
	if err != nil {
		t.Fatal(err)
	}
	missingGapPayload := fmt.Sprintf(
		`{"status":"success","summary":"已審查指定的 PR 證據","structured_payload":{"context_status":"unlocatable","requests":[],"report":%q,"findings":[],"limitations":[{"kind":"missing_context","impact":%q}],"labels":%s}}`,
		preservedReport, preservedLimitation, labelsJSON,
	)
	validGLM := fmt.Sprintf(
		`{"status":"success","summary":"已審查指定的 PR 證據","structured_payload":{"context_status":"sufficient","requests":[],"report":"第二個審查模型未發現其他問題。","findings":[],"limitations":[],"labels":%s,"gap_labels":{"github_patch_gaps":%q}}}`,
		labelsJSON, translatedGapLabel,
	)

	for _, statusOnlyRepair := range []bool{false, true} {
		name := "field-specific repair accepts report"
		if statusOnlyRepair {
			name = "status-only repair preserves gap_labels issue"
		}
		t.Run(name, func(t *testing.T) {
			checkout, logPath := fakePRLookupCheckout(t, nil)
			pagesPath := filepath.Join(t.TempDir(), "files.json")
			pagesJSON := `[{"filename":"source.go","status":"modified","additions":1}]`
			if err := os.WriteFile(pagesPath, []byte("["+pagesJSON+"]"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PR_LOOKUP_STATE", "OPEN")
			t.Setenv("PR_LOOKUP_CHANGED_FILES", "1")
			t.Setenv("PR_LOOKUP_FILE_PAGES", pagesPath)

			var coordinator atomic.Pointer[Coordinator]
			var turnsMu sync.Mutex
			turns := map[string]int{}
			readCalls := map[string]int{}
			var integrateTurns atomic.Int32
			var sawRepairPrompt atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var request struct {
					Model    string          `json:"model"`
					Messages json.RawMessage `json:"messages"`
					Tools    []struct {
						Function struct {
							Name       string `json:"name"`
							Parameters struct {
								Required   []string       `json:"required"`
								Properties map[string]any `json:"properties"`
							} `json:"parameters"`
						} `json:"function"`
					} `json:"tools"`
				}
				body, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Error(readErr)
					return
				}
				if err := json.Unmarshal(body, &request); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
					if item.ContractID == "integrate-pr" && item.Status == TaskInProgress && item.WorksetBinding != nil && len(item.WorksetBinding.RequiredReads) > 0 &&
						strings.Contains(string(request.Messages), item.WorksetBinding.RequiredReads[0].ArtifactID) {
						iturn := int(integrateTurns.Add(1))
						if iturn == 1 {
							assertPRIntegratorCounterEvidenceGuidance(t, request.Messages)
							var citation map[string]any
							for _, tool := range request.Tools {
								if tool.Function.Name == submitResultToolName {
									citation = candidateSchemaAt(map[string]any{"properties": tool.Function.Parameters.Properties}, "/structured_payload/counter_evidence/0/evidence")
								}
							}
							if citation["type"] != "array" || !strings.Contains(fmt.Sprint(citation["description"]), "Exactly one observed discovery key from this task") {
								t.Errorf("provider citation schema = %v", citation)
							}
						}
						if iturn <= len(item.WorksetBinding.RequiredReads) {
							req := item.WorksetBinding.RequiredReads[iturn-1]
							args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0,"byte_limit":16384}`, req.ArtifactID)
							writePRCoordinatorTool(t, w, request.Model, "view_artifact", args, int64(iturn))
							return
						}
						sub := `{"status":"success","summary":"已整合審查報告","structured_payload":{"requests":[],"report":"已整合兩份審查報告，未發現跨部分問題。","findings":[],"limitations":[]}}`
						writePRCoordinatorTool(t, w, request.Model, submitResultToolName, sub, int64(iturn))
						return
					}
				}
				turnsMu.Lock()
				turns[request.Model]++
				turn := turns[request.Model]
				turnsMu.Unlock()
				switch turn {
				case 1, 2:
					turnsMu.Lock()
					readCalls[request.Model]++
					turnsMu.Unlock()
					targetSelector := "ollama/" + request.Model
					for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
						if item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 &&
							item.WorksetBinding.Bindings["review_model"] == targetSelector {
							offset, limit := 0, 64
							if turn == 2 {
								offset, limit = 64, 16384
							}
							args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":%d}`, item.WorksetBinding.Inputs[0].ID, offset, limit)
							writePRCoordinatorTool(t, w, request.Model, "view_artifact", args, int64(turn))
							return
						}
					}
					t.Errorf("missing workset item for %s", request.Model)
				case 3:
					if request.Model == glm {
						writePRCoordinatorTool(t, w, request.Model, submitResultToolName, validGLM, int64(turn))
						return
					}
					writePRCoordinatorTool(t, w, request.Model, submitResultToolName, missingGapPayload, int64(turn))
					return
				case 4:
					if request.Model != deepseek {
						t.Errorf("unexpected turn 4 for %s", request.Model)
						http.Error(w, "unexpected turn", http.StatusBadRequest)
						return
					}
					if len(request.Tools) != 1 || request.Tools[0].Function.Name != submitResultToolName ||
						!slices.Equal(request.Tools[0].Function.Parameters.Required, []string{"edits"}) {
						t.Errorf("repair turn advertised %+v, want edits-only submit_result", request.Tools)
					}
					messages := string(request.Messages)
					for _, want := range []string{
						"/structured_payload/gap_labels",
						"missing_property",
						"/status",
						"projected_status",
						"gap_labels keys (one entry per key, no other keys): github_patch_gaps",
					} {
						if !strings.Contains(messages, want) {
							t.Errorf("repair prompt missing %q", want)
						}
					}
					sawRepairPrompt.Store(true)
					edits := fmt.Sprintf(`{"edits":[{"operation":"replace","path":"/status","value":"completed_with_gaps"},{"operation":"add","path":"/structured_payload/gap_labels","value":{"github_patch_gaps":%q}}]}`, translatedGapLabel)
					if statusOnlyRepair {
						edits = `{"edits":[{"operation":"replace","path":"/status","value":"completed_with_gaps"}]}`
					}
					writePRCoordinatorTool(t, w, request.Model, submitResultToolName, edits, int64(turn))
					return
				default:
					t.Errorf("unexpected turn %d for %s", turn, request.Model)
					http.Error(w, "unexpected turn", http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)

			selectors := []string{"ollama/" + deepseek, "ollama/" + glm}
			c := newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, selectors)
			assignments := []RunInputAssignment{
				{Name: "pr.target", RawValue: []byte(`{"action":"review","repository":"kjelly/hufu","number":62,"response_language":"zh-TW"}`), Source: RunInputSourceCLI},
				{Name: "pr.review-models", RawValue: []byte(fmt.Sprintf(`[%q,%q]`, selectors[0], selectors[1])), Source: RunInputSourceCLI},
				{Name: "pr.publish-review", RawValue: []byte("false"), Source: RunInputSourceCLI},
			}
			c.SetRunInputAssignments(assignments)
			c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
				if request.InputName == "pr.target-language" {
					return json.RawMessage(`"zh-TW"`), nil
				}
				return json.RawMessage(`{"action":"review","repository":"kjelly/hufu","number":62}`), nil
			}))
			coordinator.Store(c)

			ctx, endRun := c.beginInvocationExecutionRun(t.Context())
			endRun = sync.OnceFunc(endRun)
			t.Cleanup(endRun)
			if err := c.AdmitExecutionPolicy(); err != nil {
				t.Fatal(err)
			}
			if err := c.resolveRunInputsForInvocation(ctx, "請用繁體中文審查 kjelly/hufu#62"); err != nil {
				t.Fatal(err)
			}
			if err := c.phaseWorkflow.Start(); err != nil {
				t.Fatal(err)
			}

			if output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "fetch-pr", Goal: "fetch-pr"}}); err != nil {
				t.Fatalf("fetch-pr: %v (%s)", err, output)
			}
			_, analyzeErr := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "analyze-pr", Goal: "analyze-pr"}})
			if !sawRepairPrompt.Load() {
				t.Fatal("repair prompt was never reached")
			}

			var repairedItem *TodoItem
			for _, item := range c.taskTracker.TodoList().Items() {
				if item.ContractID == "analyze-pr" && item.WorksetBinding != nil && item.WorksetBinding.Bindings["review_model"] == selectors[0] {
					repairedItem = item
				}
			}
			if repairedItem == nil {
				t.Fatal("missing repaired analyze-pr task")
			}
			events, err := c.EventJournal().ReadEvents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var observations, settlements int
			for _, event := range events {
				if event.TaskID != repairedItem.ID {
					continue
				}
				switch event.Type {
				case string(EventArtifactReadCoverageObserved):
					observations++
				case string(EventProviderInvocationSettled):
					settlements++
				}
			}
			turnsMu.Lock()
			deepseekReads := readCalls[deepseek]
			turnsMu.Unlock()
			if observations != 2 || settlements != 4 || deepseekReads != 2 {
				t.Fatalf("unexpected work/repair counts: observations=%d settlements=%d readCalls=%d", observations, settlements, deepseekReads)
			}
			if statusOnlyRepair {
				pin := repairedItem.ResultCandidate
				if analyzeErr == nil || repairedItem.Status != TaskBlocked || pin == nil || pin.Prepared || pin.Version != 1 {
					t.Fatalf("status-only repair advanced the candidate: err=%v status=%s candidate=%+v", analyzeErr, repairedItem.Status, pin)
				}
				if len(pin.Issues) != 2 || pin.Issues[0].Code != "missing_property" ||
					pin.Issues[0].Pointer != "/structured_payload/gap_labels" ||
					pin.Issues[1].Code != "projected_status" || pin.Issues[1].Pointer != "/status" {
					t.Fatalf("lost original diagnostics after status-only edit: %+v", pin.Issues)
				}
				document, err := c.loadResultCandidate(ctx, repairedItem, pin)
				if err != nil || document["status"] != TaskResultStatusSuccess {
					t.Fatalf("status-only edit changed the rejected submission: %v", err)
				}
				return
			}
			if analyzeErr != nil {
				t.Fatalf("analyze-pr failed after field-specific repair: %v", analyzeErr)
			}
			if repairedItem.Status != TaskDone || repairedItem.TypedResult == nil ||
				repairedItem.TypedResult.Status != TaskResultStatusCompletedWithGaps ||
				repairedItem.TypedResult.StructuredPayload == nil ||
				len(repairedItem.TypedResult.FilesRead) == 0 ||
				repairedItem.ExecutionReceipt == nil || repairedItem.ExecutionReceipt.RepairProvenance == nil || !repairedItem.ExecutionReceipt.RepairProvenance.Success {
				t.Fatalf("analyze-pr did not preserve repair provenance and read receipts: %+v", repairedItem)
			}
			repairedPayload := string(repairedItem.TypedResult.StructuredPayload.Value)
			for _, want := range []string{preservedReport, preservedLimitation, translatedGapLabel} {
				if !strings.Contains(repairedPayload, want) {
					t.Errorf("repaired payload lost %q: %s", want, repairedPayload)
				}
			}

			for _, step := range []struct {
				agent    string
				contract string
			}{
				{"reviewer", "prepare-discovery"},
				{"integrator", "integrate-pr"},
				{"reviewer", "prepare-followup"},
				{"reviewer", "collect-finding-context"},
				{"reviewer", "collect-more-1"},
				{"reviewer", "collect-more-2"},
				{"reviewer", "finish-finding-review"},
				{"reviewer", "publish-pr-review"},
				{"reviewer", "verify-pr-publication"},
			} {
				if output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: step.agent, ContractID: step.contract, Goal: step.contract}}); err != nil {
					t.Fatalf("%s: %v (%s)", step.contract, err, output)
				}
			}
			finish, err := (&finishTool{coordinator: c}).Run(ctx, fantasy.ToolCall{Input: `{"response":"已完成審查。"}`})
			if err != nil || finish.IsError {
				t.Fatalf("finish: %v (%s)", err, finish.Content)
			}
			runResult := c.LastRunResult()
			if runResult == nil || runResult.Outcome != RunOutcomeCompleted || !runResult.GoalSatisfied {
				t.Fatalf("final run result not accepted: %+v", runResult)
			}
			for _, want := range []string{preservedReport, "已整合兩份審查報告，未發現跨部分問題。", preservedLimitation, translatedGapLabel} {
				if !strings.Contains(runResult.Response, want) {
					t.Errorf("final report missing %q:\n%s", want, runResult.Response)
				}
			}
			if strings.Contains(runResult.Response, "Published review:") {
				t.Errorf("final report unexpectedly claims publication:\n%s", runResult.Response)
			}
			var fetchCount int
			for _, item := range c.taskTracker.TodoList().Items() {
				if item.Status != TaskDone {
					t.Fatalf("unresolved task %s (%s): status=%s", item.ID, item.ContractID, item.Status)
				}
				if item.ContractID == "fetch-pr" {
					fetchCount++
				}
				if item.ContractID == "verify-pr-publication" {
					if published, _ := item.TypedResult.RuntimeOutputs["published"].(bool); published {
						t.Fatalf("publication unexpectedly enabled: %+v", item.TypedResult.RuntimeOutputs)
					}
				}
			}
			if fetchCount != 1 {
				t.Fatalf("fetch-pr ran %d times, want 1", fetchCount)
			}
			if writes := prPublicationWrites(t, logPath); len(writes) != 0 {
				t.Fatalf("publication disabled, but GitHub writes occurred: %v", writes)
			}
		})
	}
}
