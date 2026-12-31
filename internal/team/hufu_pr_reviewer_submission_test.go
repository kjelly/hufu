package team

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/config"
)

const reviewLocation = `{"line":1,"path":"example.go","side":"new"}`
const reviewContextPath = "/structured_payload/findings/0/context"

const paddedReviewDetail = "The patch ignores the cleanup error and loses its diagnostic. 原文末尾"

func TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const minimax = "minimax-m3.1-flash:cloud"
	for _, mode := range []string{"context", "context-side", "context-source", "context-key"} {
		t.Run(mode, func(t *testing.T) {
			testHufuPRReviewerSubmissions(t, []string{minimax, deepseek}, map[string]string{minimax: "low", deepseek: "none"}, false, mode)
		})
	}
	const glm = "glm-5.3-flash:cloud"
	const namespaced = "vendor/reviewer:tag"
	t.Run("repeated empty output uses only the final repair slot", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{"limited", glm}, map[string]string{"limited": "low", glm: "low", "primary": "low"}, true, "exhausted", func(session *TeamSession, _ string) { session.Config.ResultRepairFallbackModel = "ollama/primary" })
	})
	t.Run("cloud pair", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{deepseek, glm}, map[string]string{deepseek: "none", glm: "low"}, true, "")
	})
	t.Run("finding with excess surrounding whitespace", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{deepseek, glm}, map[string]string{deepseek: "none", glm: "low"}, true, "length")
	})
	for _, mode := range []string{"type", "status"} {
		t.Run("full report cannot replace a pinned candidate/"+mode, func(t *testing.T) {
			testHufuPRReviewerSubmissions(t, []string{deepseek, glm}, map[string]string{deepseek: "none", glm: "low"}, true, mode)
		})
	}
	for _, severity := range []string{`"critical"`, `5`} {
		t.Run("pinned severity cannot be downgraded/"+severity, func(t *testing.T) {
			testHufuPRReviewerSubmissions(t, []string{deepseek, glm}, map[string]string{deepseek: "none", glm: "low"}, true, severity)
		})
	}
	t.Run("canonical limit rejection cannot reopen full submission", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{deepseek, glm}, map[string]string{deepseek: "none", glm: "low"}, true, "max_items")
	})
	t.Run("namespaced model", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{namespaced, glm}, map[string]string{namespaced: "high", glm: "low"}, false, "",
			func(session *TeamSession, providerURL string) {
				session.Agents["reviewer"].ReasoningEffortByModel["ollama/"+namespaced] = "high"
				session.Config.Providers = map[string]config.ProviderConfig{
					"vendor": {ProviderURL: providerURL + "/unexpected-provider/v1"},
				}
			})
	})
}

func testHufuPRReviewerSubmissions(t *testing.T, models []string, efforts map[string]string, repairStatus bool, repairMode string, configure ...func(*TeamSession, string)) {
	t.Helper()
	repairLength, rejectFullRepair := repairMode == "length", repairMode == "type" || repairMode == "status"
	rejectSeverity := repairMode == `"critical"` || repairMode == `5`
	rejectCanonicalLimit := repairMode == "max_items"
	checkContext := strings.HasPrefix(repairMode, "context")
	rejectRepair := repairMode == "context-side" || repairMode == "context-source" || rejectFullRepair || rejectSeverity || rejectCanonicalLimit
	checkout, _ := fakePRLookupCheckout(t, nil)
	var coordinator atomic.Pointer[Coordinator]
	var requestsMu sync.Mutex
	requests := map[string]int{}
	limitations := []string{"No callers outside the assigned evidence were inspected.", "No integration environment was available."}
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
			ToolChoice jsontext.Value `json:"tool_choice"`
			Model      string         `json:"model"`
			Messages   jsontext.Value `json:"messages"`
			Tools      []struct {
				Function struct {
					Name       string `json:"name"`
					Parameters struct {
						Properties map[string]any `json:"properties"`
						Required   []string       `json:"required"`
					} `json:"parameters"`
				} `json:"function"`
			} `json:"tools"`
			ReasoningEffort string `json:"reasoning_effort"`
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
		requestsMu.Lock()
		requests[request.Model]++
		turn := requests[request.Model]
		requestsMu.Unlock()
		wantEffort := efforts[request.Model]
		if repairMode == "exhausted" && request.Model == models[0] && turn == 4 {
			wantEffort = "none"
		}
		if wantEffort == "" || request.ReasoningEffort != wantEffort {
			t.Errorf("model %q turn %d: effort %q, want %q", request.Model, turn, request.ReasoningEffort, wantEffort)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if repairMode == "exhausted" && request.Model == "primary" {
			if turn != 1 || len(request.Tools) != 1 || request.Tools[0].Function.Name != submitResultToolName || !strings.Contains(string(request.Messages), "package example") {
				t.Errorf("fallback lost evidence or submission-only scope")
			}
			writePRCoordinatorTool(t, w, request.Model, submitResultToolName, reviewerSubmission(t, TaskResultStatusSuccess, []string{}), 5)
			return
		}
		if turn >= 3 && (len(request.Tools) != 1 || request.Tools[0].Function.Name != submitResultToolName) {
			t.Errorf("turn %d after complete coverage advertised tools %v", turn, request.Tools)
		}
		if turn >= 3 {
			var choice struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(request.ToolChoice, &choice); err != nil || choice.Function.Name != submitResultToolName {
				t.Errorf("post-coverage tool choice = %s", request.ToolChoice)
			}
		}
		if repairMode == "exhausted" && request.Model == models[0] && turn >= 3 {
			if turn > 4 {
				t.Errorf("repeated empty length retried on original model")
			}
			writeNativeRepairStream(t, w, map[string]any{"role": "assistant", "reasoning": "reasoning only"}, "length", request.Model)
			return
		}
		switch turn {
		case 1, 2:
			var info fantasy.ToolInfo
			for _, tool := range request.Tools {
				if tool.Function.Name == submitResultToolName {
					info = fantasy.ToolInfo{Name: tool.Function.Name, Parameters: tool.Function.Parameters.Properties, Required: tool.Function.Parameters.Required}
				}
			}
			if turn == 1 {
				assertPRReviewerPrompt(t, request.Messages, info)
			}
			viewerAvailable := false
			for _, tool := range request.Tools {
				viewerAvailable = viewerAvailable || tool.Function.Name == "view_artifact"
			}
			if !viewerAvailable {
				t.Error("missing viewer before required byte coverage")
			}
			for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
				if item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 {
					offset, limit := 0, 64
					if turn == 2 {
						offset, limit = 64, 16384
					}
					args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":%d}`, item.WorksetBinding.Inputs[0].ID, offset, limit)
					if turn == 2 && repairStatus && request.Model == models[0] {
						writeNativeRepairStream(t, w, map[string]any{"role": "assistant", "tool_calls": []any{
							map[string]any{"index": 0, "type": "function", "id": "review-call-2", "function": map[string]any{"name": "view_artifact", "arguments": args}},
							map[string]any{"index": 1, "type": "function", "id": "premature", "function": map[string]any{"name": submitResultToolName, "arguments": reviewerSubmission(t, TaskResultStatusSuccess, []string{})}},
						}}, "tool_calls", request.Model)
					} else {
						writePRCoordinatorTool(t, w, request.Model, "view_artifact", args, int64(turn))
					}
					return
				}
			}
		case 3:
			if repairMode == "" || checkContext {
				var wire struct {
					Tools []any `json:"tools"`
				}
				if err := json.Unmarshal(body, &wire); err != nil || len(wire.Tools) != 1 {
					t.Error("expected one submission tool")
					return
				}
				fixture, err := os.ReadFile(filepath.Join("..", "..", ".agent-teams", "hufu-pr", "evidence", "testdata", "reviewer-submit.json"))
				var want any
				if err != nil || json.Unmarshal(fixture, &want) != nil || !reflect.DeepEqual(wire.Tools[0], want) {
					t.Errorf("reviewer-submit.json must match the provider-facing submission tool (read error %v)", err)
				}
			}
			if !strings.Contains(string(request.Messages), "review-call-1") {
				t.Error("the submission turn did not retain the artifact read")
			}
			if checkContext {
				key := regexp.MustCompile(`ev_[0-9a-f]{12}`).FindString(string(request.Messages))
				location := reviewLocation
				if request.Model == models[1] && repairMode == "context-side" {
					location = "[" + reviewLocation + "]"
				} else if request.Model == models[1] {
					location = "[" + reviewLocation + `,{"path":"example.go","side":"old","match":"package example"}]`
				} else if repairMode == "context-key" {
					location = "[" + reviewLocation + "]"
					key = key[:len(key)-1]
				} else if repairMode == "context-side" {
					location = `[{"path":"example.go","side":"wrong","line":1}]`
				} else if repairMode == "context-source" {
					key = "ev_000000000000"
				}
				raw := strings.Replace(reviewerSubmission(t, TaskResultStatusSuccess, nil), `"findings":[]`, fmt.Sprintf(`"findings":[{"path":"example.go","side":"new","line":1,"severity":"warning","summary":"review evidence","detail":%q,"evidence":[%q],"context":%s}]`, paddedReviewDetail, key, location), 1)
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, raw, int64(turn))
				return
			}
			if rejectCanonicalLimit && request.Model == models[0] {
				tooMany := make([]string, 31)
				for i := range tooMany {
					tooMany[i] = fmt.Sprintf("Unverified caller %d", i+1)
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, reviewerSubmission(t, TaskResultStatusCompletedWithGaps, tooMany), int64(turn))
				return
			}
			if rejectFullRepair && request.Model == models[0] {
				// Gaps without a listed limitation cannot be settled by the
				// runtime, so the candidate stays pinned for its reviewer.
				raw := reviewerSubmission(t, TaskResultStatusCompletedWithGaps, []string{})
				if repairMode == "type" {
					raw = strings.Replace(reviewerSubmission(t, TaskResultStatusSuccess, []string{}), `"limitations":[]`, `"limitations":"Outside callers were not inspected."`, 1)
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, raw, int64(turn))
				return
			}
			if (repairLength || rejectSeverity) && request.Model == models[0] {
				key := regexp.MustCompile(`ev_[0-9a-f]{12}`).FindString(string(request.Messages))
				if key == "" {
					t.Error("missing issued evidence key")
				}
				detail, severity := strings.Repeat(" ", 1200)+paddedReviewDetail, `"warning"`
				status := TaskResultStatusSuccess
				if rejectSeverity {
					detail, severity, status = paddedReviewDetail, repairMode, TaskResultStatusCompletedWithGaps
				}
				raw := strings.Replace(reviewerSubmission(t, status, limitations), `"findings":[]`, fmt.Sprintf(`"findings":[{"path":"example.go","severity":%s,"summary":"review evidence","detail":%q,"evidence":[%q]}]`, severity, detail, key), 1)
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, raw, int64(turn))
				return
			}
			if request.Model == models[1] {
				submission := `{"status":"completed_with_gaps","summary":"Reviewed the assigned source part"}`
				if repairStatus {
					submission = reviewerSubmission(t, TaskResultStatusSuccess, limitations)
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, submission, int64(turn))
				return
			}
			if !repairStatus {
				writeNativeRepairStream(t, w, map[string]any{"role": "assistant", "content": "Reviewed the delivered evidence."}, "stop", request.Model)
				return
			}
			writePRCoordinatorTool(t, w, request.Model, "view_artifact", `{"byte_offset":"invalid"}`, 2)
			return
		case 4, 5:
			if checkContext {
				if repairMode == "context-key" {
					const target = "/structured_payload/findings/0/evidence/0"
					messages := string(request.Messages)
					key := regexp.MustCompile(`ev_[0-9a-f]{12}`).FindString(messages)
					if turn != 4 || request.Model != models[0] || len(request.Tools) != 1 || !slices.Equal(request.Tools[0].Function.Parameters.Required, []string{"edits"}) ||
						key == "" || !strings.Contains(messages, target) || !strings.Contains(messages, "evidence_reference_unknown") || !strings.Contains(messages, paddedReviewDetail) {
						t.Error("missing pinned finding, observed key or edits-only repair")
					}
					writePRCoordinatorTool(t, w, request.Model, submitResultToolName, fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, target, key), int64(turn))
					return
				}
				pointer := reviewContextPath
				if repairMode == "context-side" {
					pointer += "/0/side"
				}
				if request.Model != models[0] || !slices.Equal(request.Tools[0].Function.Parameters.Required, []string{"edits"}) || !strings.Contains(string(request.Messages), pointer) {
					t.Errorf("unexpected repair for %s, want edits at %s", request.Model, pointer)
				}
				if repairMode == "context" && (!strings.Contains(string(request.Messages), "invalid_type") || !strings.Contains(string(request.Messages), jsonStringContent(`"value":[`+reviewLocation+`]`))) {
					t.Error("missing invalid_type or exact singleton repair example")
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, `{"edits":[{"operation":"replace","path":"`+reviewContextPath+`","value":[`+reviewLocation+`]}]}`, int64(turn))
				return
			}
			if rejectCanonicalLimit && request.Model == models[0] {
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, reviewerSubmission(t, TaskResultStatusSuccess, []string{}), int64(turn))
				return
			}
			if rejectRepair && request.Model == models[0] {
				if len(request.Tools) != 1 || !slices.Equal(request.Tools[0].Function.Parameters.Required, []string{"edits"}) {
					t.Error("a pinned candidate did not switch to edits-only repair")
				}
				args := reviewerSubmission(t, TaskResultStatusSuccess, []string{})
				if rejectSeverity {
					args = `{"edits":[{"operation":"replace","path":"/structured_payload/findings/0/severity","value":"info"}]}`
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, args, int64(turn))
				return
			}
			messages := string(request.Messages)
			if repairLength && request.Model == models[0] {
				if len(request.Tools) != 1 || !slices.Equal(request.Tools[0].Function.Parameters.Required, []string{"edits"}) ||
					!strings.Contains(messages, "原文末尾") || !strings.Contains(messages, "max_length") {
					t.Error("oversized finding did not reach field-only repair with its complete text")
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, fmt.Sprintf(`{"edits":[{"operation":"replace","path":"/structured_payload/findings/0/detail","value":%q},{"operation":"replace","path":"/status","value":"completed_with_gaps"}]}`, paddedReviewDetail), int64(turn))
				return
			}
			if !repairStatus && request.Model == models[0] {
				for _, evidence := range []string{"Reviewed the delivered evidence.", "Repair Instructions", "package example", "[end of artifact]"} {
					if !strings.Contains(messages, evidence) {
						t.Errorf("handoff after prose lost %q", evidence)
					}
				}
			}
			if request.Model != models[1] {
				if repairStatus && strings.Contains(messages, "## Last rejected submit_result") {
					t.Error("repair reused a premature review")
				}
				if repairStatus && !strings.Contains(messages, "Repair Instructions") {
					t.Error("stale inspection did not terminate the work stream for result-only repair")
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, reviewerSubmission(t, TaskResultStatusSuccess, []string{}), int64(turn))
				return
			}
			if repairStatus {
				t.Error("a status with one admissible value was sent back to its reviewer")
				http.Error(w, "unexpected turn", http.StatusBadRequest)
				return
			} else if !strings.Contains(messages, structuredPayloadMissingCode) && !strings.Contains(messages, "missing required parameter: structured_payload") &&
				!strings.Contains(messages, "structured_payload is required by result contract") {
				t.Error("the repair turn omitted the missing required payload diagnostic")
			}
			writePRCoordinatorTool(t, w, request.Model, submitResultToolName, reviewerSubmission(t, TaskResultStatusCompletedWithGaps, limitations), int64(turn))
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
		if err != nil && !(rejectRepair && contractID == "analyze-pr") {
			t.Fatalf("%s: %v (%s)", contractID, err, output)
		}
	}
	events, err := c.EventJournal().ReadEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settlements := map[string]int{}
	observations := map[string]int{}
	for _, event := range events {
		if event.Type == string(EventArtifactReadCoverageObserved) {
			observations[event.TaskID]++
		}
		if event.Type != string(EventProviderInvocationSettled) {
			continue
		}
		record, err := decodeProviderInvocationSettlement(event)
		if err != nil || event.Attempt == 0 || (record.FinishReason != fantasy.FinishReasonToolCalls && record.FinishReason != fantasy.FinishReasonStop && !(repairMode == "exhausted" && record.FinishReason == fantasy.FinishReasonLength)) {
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
		wantCalls, wantStatus := 4, TaskResultStatusSuccess
		needsRepair := item.WorksetBinding.Bindings["review_model"] == selectors[1]
		if repairMode == "exhausted" && !needsRepair {
			wantCalls = 5
			history := protocolRepairHistory(item.ExecutionReceipt)
			if len(history) != 2 || !item.ExecutionReceipt.WorkEmptyOutputLimit || history[0].RetryDecision != switchEmptyLimit || history[1].Model != "ollama/primary" || !history[1].Success || item.ExecutionReceipt.ExecutionTarget.String() != selectors[0] {
				t.Fatalf("unexpected repair history: work limit=%v, turns=%d, target=%v", item.ExecutionReceipt.WorkEmptyOutputLimit, len(history), item.ExecutionReceipt.ExecutionTarget)
			}
		}
		if needsRepair || repairLength {
			wantCalls, wantStatus = 4, TaskResultStatusCompletedWithGaps
		}
		if checkContext && needsRepair {
			wantCalls, wantStatus = 3, TaskResultStatusSuccess
		}
		// Listed limitations under a success status, padding around a
		// finding and an object where a list is required each admit one
		// correction. The runtime applies it in the submitting call.
		runtimeCorrected := needsRepair && repairStatus || !needsRepair && (repairLength || repairMode == "context")
		if runtimeCorrected {
			wantCalls = 3
		}
		if rejectCanonicalLimit && !needsRepair {
			if item.Status != TaskBlocked || c.GetTaskResult(item.ID) != nil || observations[item.ID] != 2 || settlements[item.ID] != 3 {
				t.Fatalf("canonical rejection reopened submission: status=%s candidate=%v reads=%d calls=%d", item.Status, item.ResultCandidate != nil, observations[item.ID], settlements[item.ID])
			}
			continue
		}
		if repairMode == "context-source" && !needsRepair {
			if item.Status != TaskBlocked || item.TypedResult != nil && taskResultStatusIsSuccessful(item.TypedResult.Status) || item.ResultCandidate == nil ||
				!item.ResultCandidate.Prepared || item.ResultCandidate.Version != 2 || observations[item.ID] != 2 || settlements[item.ID] != 3 {
				t.Fatalf("unknown evidence after structural edit: status=%s candidate=%+v reads=%d calls=%d", item.Status, item.ResultCandidate, observations[item.ID], settlements[item.ID])
			}
			doc, err := c.loadResultCandidate(ctx, item, item.ResultCandidate)
			key, keyErr := resolveJSONPointer(doc, "/structured_payload/findings/0/evidence/0")
			if err != nil || keyErr != nil || key != "ev_000000000000" {
				t.Fatalf("rejected source changed: %v, %v, %v", key, err, keyErr)
			}
			continue
		}
		if rejectRepair && !needsRepair {
			if item.Status != TaskBlocked || item.TypedResult != nil && taskResultStatusIsSuccessful(item.TypedResult.Status) ||
				item.ResultCandidate == nil || item.ResultCandidate.Version != 1 ||
				observations[item.ID] != 2 || settlements[item.ID] < 4 || settlements[item.ID] > 5 {
				t.Fatalf("rejected repair replaced the candidate or reopened work: status=%s candidate=%v reads=%d calls=%d", item.Status, item.ResultCandidate != nil, observations[item.ID], settlements[item.ID])
			}
			if rejectSeverity {
				assertPinnedPRSeverity(t, c, events, item, repairMode)
			}
			continue
		}
		if runtimeCorrected {
			if item.ResultCandidate == nil || !item.ResultCandidate.Prepared || item.ResultCandidate.Version != 2 || item.ResultCandidate.ParentSHA256 == "" {
				t.Errorf("task %s lost the rejected original of a runtime correction: %+v", item.ID, item.ResultCandidate)
			}
		} else if !needsRepair && (item.ExecutionReceipt == nil || item.ExecutionReceipt.RepairProvenance == nil || !item.ExecutionReceipt.RepairProvenance.Success) {
			t.Error("missing result-only repair receipt")
		}
		if observations[item.ID] != 2 {
			t.Errorf("task %s produced %d artifact read receipts, want two", item.ID, observations[item.ID])
		}
		if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.Status != wantStatus ||
			len(item.TypedResult.FilesRead) == 0 || settlements[item.ID] != wantCalls {
			t.Errorf("task %s did not settle as %s with observed reads in %d calls, status %s, calls %d", item.ID, wantStatus, wantCalls, item.Status, settlements[item.ID])
			continue
		}

		if (repairLength || checkContext) && !needsRepair {
			var payload struct {
				Findings []map[string]any `json:"findings"`
			}
			expected := []map[string]any{{"path": "example.go", "severity": "warning", "summary": "review evidence",
				"detail": paddedReviewDetail, "evidence": []any{item.WorksetBinding.Inputs[0].ID}}}
			if checkContext {
				expected[0]["side"], expected[0]["line"] = "new", 1
				expected[0]["context"] = []any{map[string]any{"path": "example.go", "side": "new", "line": 1}}
			}
			if item.TypedResult.StructuredPayload == nil || json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload) != nil ||
				!sameCanonicalEvidence(expected, payload.Findings) {
				t.Errorf("task %s repaired finding or source changed: %v", item.ID, payload.Findings)
			}
		}

		if !checkContext && (needsRepair || repairLength) {
			var payload struct {
				Limitations []map[string]string `json:"limitations"`
			}
			if item.TypedResult.StructuredPayload == nil || json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload) != nil ||
				!sameCanonicalEvidence(payload.Limitations, reviewerImpacts(limitations)) {
				t.Errorf("task %s limitations after repair = %v, want %q", item.ID, payload.Limitations, limitations)
			}
		}
	}
	if repairMode == "context-key" {
		w := &condenseWorkflow{c: c, ctx: ctx, serverURL: server.URL}
		routes, err := json.Marshal(selectors)
		if err != nil {
			t.Fatal(err)
		}
		w.restart(t, RunInputAssignment{Name: "pr.review-models", RawValue: routes, Source: RunInputSourceCLI})
		if resumed, err := w.c.ResumeInterruptedTasks(w.ctx); err != nil || resumed != 0 {
			t.Fatalf("restart ran %d tasks: %v", resumed, err)
		}
		replay := ReduceToSessionData(events)
		replayed := 0
		for _, part := range replay.Tasks {
			if part.ContractID != "analyze-pr" {
				continue
			}
			replayed++
			restored := w.c.todoItemByID(part.ID)
			if restored == nil || restored.Status != TaskDone || !sameCanonicalEvidence(part.TypedResult, restored.TypedResult) ||
				!sameCanonicalEvidence(part.ExecutionReceipt, restored.ExecutionReceipt) {
				t.Fatalf("restart changed accepted part %s", part.ID)
			}
		}
		if replayed != items {
			t.Fatalf("replayed %d of %d parts", replayed, items)
		}
	}
	if items != len(models) {
		t.Fatalf("review tasks = %d, want %d", items, len(models))
	}
}

func assertPinnedPRSeverity(t *testing.T, c *Coordinator, events []RunEvent, item *TodoItem, severity string) {
	t.Helper()
	for _, replayed := range ReduceToTodoList(events) {
		if replayed.ID != item.ID {
			continue
		}
		pin := replayed.ResultCandidate
		if replayed.Status != TaskBlocked || pin == nil || pin.Prepared || pin.Version != 1 || pin.SHA256 != item.ResultCandidate.SHA256 {
			t.Fatalf("replay did not retain the original unprepared pin: status=%s, candidate=%v", replayed.Status, pin != nil)
		}
		document, err := c.loadResultCandidate(t.Context(), replayed, pin)
		if err != nil {
			t.Fatal(err)
		}
		value, err := resolveJSONPointer(document, "/structured_payload/findings/0/severity")
		got, marshalErr := json.Marshal(value)
		if err != nil || marshalErr != nil || string(got) != severity {
			t.Fatalf("pinned severity = %s, want %s (%v, %v)", got, severity, err, marshalErr)
		}
		return
	}
	t.Fatal("replay omitted the rejected reviewer task")
}

func reviewerImpacts(notes []string) []map[string]string {
	impacts := make([]map[string]string, 0, len(notes))
	for _, note := range notes {
		impacts = append(impacts, map[string]string{"kind": "other", "impact": note})
	}
	return impacts
}

func reviewerSubmission(t *testing.T, status string, limitations []string) string {
	t.Helper()
	raw, err := json.Marshal(reviewerImpacts(limitations))
	if err != nil {
		t.Error(err)
	}
	return fmt.Sprintf(`{"status":%q,"summary":"Reviewed the assigned source part","structured_payload":{"context_status":"sufficient","requests":[],"report":"The reviewed diff has no actionable defect.","findings":[],"limitations":%s}}`, status, raw)
}

func assertPRReviewerPrompt(t *testing.T, messages jsontext.Value, info fantasy.ToolInfo) {
	t.Helper()
	required := slices.Sorted(slices.Values(info.Required))
	if want := []string{"status", "structured_payload", "summary"}; !slices.Equal(required, want) {
		t.Errorf("reviewer submit_result required fields = %v, want %v", required, want)
	}
	properties := slices.Sorted(maps.Keys(info.Parameters))
	if want := []string{"status", "structured_payload", "summary"}; !slices.Equal(properties, want) {
		t.Errorf("reviewer submit_result exposed fields = %v, want %v", properties, want)
	}
	for _, line := range []string{
		"Required submit_result fields for this task: `" + strings.Join(required, "`, `") + "`.",
		"Legal top-level submit_result fields for this task: `" + strings.Join(properties, "`, `") + "`.",
		"`evidence` is not a legal field for this task at the top level.",
		jsonStringContent(`use status "completed_with_gaps" when the array at "/structured_payload/limitations" has any item and "success" when it is empty`),
		"Pass `structured_payload` as a JSON object.",
		jsonStringContent("Inside `structured_payload.report` (and other string fields), escape literal double quotes as `\\\"` (for example, `case \\\"$*\\\" in`) rather than quoting `structured_payload` as a string."),
		jsonStringContent(`"context":[{"path":"internal/example.go","side":"new","line":42}]`),
		"Never send `findings[].match`",
		jsonStringContent(`"context":[{"path":"internal/example.go","side":"old","match":"func checkInput("}]`),
		jsonStringContent("Keep each limitation to\none concise sentence."),
		jsonStringContent("state their count and effect instead of listing\npaths."),
	} {
		if !strings.Contains(string(messages), line) {
			t.Errorf("reviewer prompt omitted %q", line)
		}
	}
	_, tail, found := strings.Cut(string(messages), "Schema-valid submit_result payload example: `")
	escaped, _, closed := strings.Cut(tail, "`.")
	var example string
	if !found || !closed || json.Unmarshal([]byte(`"`+escaped+`"`), &example) != nil {
		t.Error("the reviewer request has no JSON submission example")
		return
	}
	if err := validateToolArguments(example, info); err != nil {
		t.Errorf("reviewer submission example violates the advertised schema: %v", err)
	}
	var payload map[string]jsontext.Value
	if err := json.Unmarshal([]byte(example), &payload); err != nil {
		t.Error(err)
	}
	structured := string(payload["structured_payload"])
	if !strings.Contains(structured, `"report"`) || !strings.Contains(structured, `"limitations"`) ||
		strings.Contains(structured, `"scope"`) || payload["files_read"] != nil {
		t.Errorf("example misrepresents model-owned review fields: %s", example)
	}
	for _, invalid := range []string{`null`, `[]`, fmt.Sprintf("%q", structured)} {
		bad := strings.Replace(example, structured, invalid, 1)
		if validateToolArguments(bad, info) == nil {
			t.Errorf("reviewer schema accepted a non-object structured payload: %s", invalid)
		}
	}
	structuredParam, _ := info.Parameters["structured_payload"].(map[string]any)
	fields := structuredParam["properties"].(map[string]any)
	findings := fields["findings"].(map[string]any)
	row := findings["items"].(map[string]any)
	finding := row["properties"].(map[string]any)
	description, _ := findings["description"].(string)
	for _, term := range []string{"Never send findings[].match", "findings[].context[].match", "requests[].match", "line requires side"} {
		if !strings.Contains(description, term) {
			t.Errorf("finding schema omitted %q", term)
		}
	}
	if row["additionalProperties"] != false || finding["match"] != nil {
		t.Error("finding permits a direct match")
	}
	for _, locations := range []any{fields["requests"], finding["context"]} {
		locator := locations.(map[string]any)["items"].(map[string]any)
		props := locator["properties"].(map[string]any)
		if choices, _ := locator["oneOf"].([]any); len(choices) != 2 {
			t.Errorf("wire descriptor omitted locator alternatives: %v", locator)
		}
		if locator["additionalProperties"] != false || props["match"] == nil || props["line"] == nil || !sameCanonicalEvidence(locator["required"], []string{"path", "side"}) {
			t.Errorf("incomplete lookup schema: %v", locator)
		}
	}
	detail, _ := finding["detail"].(map[string]any)
	description, _ = detail["description"].(string)
	assertReviewerDetailGuidance(t, description)
}

func TestHufuPRReviewerContextLocatorExclusivity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const glm = "glm-5.3-flash:cloud"
	for _, tc := range []struct {
		name           string
		overlapOnFirst bool
	}{
		{name: "overlapping line and match stops for review and preserves candidate", overlapOnFirst: true},
		{name: "line-only and match-only locators succeed", overlapOnFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout, _ := fakePRLookupCheckout(t, nil)
			var coordinator atomic.Pointer[Coordinator]
			var requestsMu sync.Mutex
			requests := map[string]int{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var request struct {
					Model    string         `json:"model"`
					Messages jsontext.Value `json:"messages"`
					Tools    []struct {
						Function struct {
							Name       string `json:"name"`
							Parameters struct {
								Properties map[string]any `json:"properties"`
								Required   []string       `json:"required"`
							} `json:"parameters"`
						} `json:"function"`
					} `json:"tools"`
				}
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				requestsMu.Lock()
				requests[request.Model]++
				turn := requests[request.Model]
				requestsMu.Unlock()
				switch turn {
				case 1, 2:
					if turn == 1 {
						var info fantasy.ToolInfo
						for _, tool := range request.Tools {
							if tool.Function.Name == submitResultToolName {
								info = fantasy.ToolInfo{Name: tool.Function.Name, Parameters: tool.Function.Parameters.Properties, Required: tool.Function.Parameters.Required}
							}
						}
						assertPRReviewerPrompt(t, request.Messages, info)
					}
					for _, item := range coordinator.Load().taskTracker.TodoList().Items() {
						if item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 {
							offset, limit := 0, 64
							if turn == 2 {
								offset, limit = 64, 16384
							}
							args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":%d}`, item.WorksetBinding.Inputs[0].ID, offset, limit)
							writePRCoordinatorTool(t, w, request.Model, "view_artifact", args, int64(turn))
							return
						}
					}
				case 3:
					key := regexp.MustCompile(`ev_[0-9a-f]{12}`).FindString(string(request.Messages))
					if key == "" {
						t.Error("missing issued evidence key")
					}
					contextJSON := `{"path":"example.go","side":"new","line":78}`
					if tc.overlapOnFirst && request.Model == glm {
						contextJSON = `{"path":"example.go","side":"new","line":78,"match":"package example"}`
					} else if !tc.overlapOnFirst && request.Model == deepseek {
						contextJSON = `{"path":"example.go","side":"new","match":"package example"}`
					}
					finding := fmt.Sprintf(`{"path":"example.go","line":78,"side":"new","severity":"warning","summary":"review evidence","detail":%q,"context":[%s],"evidence":[%q]}`, paddedReviewDetail, contextJSON, key)
					raw := strings.Replace(reviewerSubmission(t, TaskResultStatusSuccess, []string{}), `"findings":[]`, `"findings":[`+finding+`]`, 1)
					writePRCoordinatorTool(t, w, request.Model, submitResultToolName, raw, int64(turn))
					return
				default:
					t.Errorf("unexpected turn %d for %s", turn, request.Model)
					http.Error(w, "unexpected turn", http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			selectors := []string{"ollama/" + deepseek, "ollama/" + glm}
			c := newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, selectors)
			coordinator.Store(c)
			ctx, _ := startPRReviewTestRun(t, c)
			for _, contractID := range []string{"fetch-pr", "analyze-pr"} {
				output, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: contractID, Goal: contractID}})
				if err != nil && !(tc.overlapOnFirst && contractID == "analyze-pr") {
					t.Fatalf("%s: %v (%s)", contractID, err, output)
				}
			}
			events, err := c.EventJournal().ReadEvents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			settlements := map[string]int{}
			for _, event := range events {
				if event.Type == string(EventProviderInvocationSettled) {
					settlements[event.TaskID]++
				}
			}
			for _, item := range c.taskTracker.TodoList().Items() {
				if item.ContractID != "analyze-pr" {
					continue
				}
				if tc.overlapOnFirst && item.WorksetBinding.Bindings["review_model"] == selectors[1] {
					if item.Status != TaskBlocked || item.ResultCandidate == nil || item.ResultCandidate.Prepared || settlements[item.ID] != 3 {
						t.Fatalf("overlap candidate: status=%s candidate=%v calls=%d", item.Status, item.ResultCandidate != nil, settlements[item.ID])
					}
					if item.ExecutionReceipt == nil || item.ExecutionReceipt.RepairProvenance == nil ||
						!strings.Contains(item.ExecutionReceipt.RepairProvenance.Error, "candidate_requires_review") {
						t.Fatalf("overlap candidate did not record review stop: %+v", item.ExecutionReceipt)
					}
					if len(item.ResultCandidate.Issues) != 1 || item.ResultCandidate.Issues[0].Code != "one_of_overlap" ||
						item.ResultCandidate.Issues[0].Pointer != "/structured_payload/findings/0/context/0" {
						t.Fatalf("unexpected overlap diagnostics: %+v", item.ResultCandidate.Issues)
					}
					doc, err := c.loadResultCandidate(ctx, item, item.ResultCandidate)
					if err != nil {
						t.Fatal(err)
					}
					line, _ := resolveJSONPointer(doc, "/structured_payload/findings/0/context/0/line")
					match, _ := resolveJSONPointer(doc, "/structured_payload/findings/0/context/0/match")
					if fmt.Sprint(line) != "78" || match != "package example" {
						t.Fatalf("preserved candidate altered context locator: line=%v match=%v", line, match)
					}
					continue
				}
				if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.Status != TaskResultStatusSuccess {
					t.Fatalf("valid context locator did not complete: status=%s result=%+v", item.Status, item.TypedResult)
				}
			}
		})
	}
}
