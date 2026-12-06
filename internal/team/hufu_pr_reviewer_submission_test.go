package team

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/config"
)

func TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const glm = "glm-5.3-flash:cloud"
	const namespaced = "vendor/reviewer:tag"
	t.Run("cloud pair", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{deepseek, glm}, map[string]string{deepseek: "none", glm: "low"}, true)
	})
	t.Run("namespaced model", func(t *testing.T) {
		testHufuPRReviewerSubmissions(t, []string{namespaced, glm}, map[string]string{namespaced: "high", glm: "low"}, false,
			func(session *TeamSession, providerURL string) {
				session.Agents["reviewer"].ReasoningEffortByModel["ollama/"+namespaced] = "high"
				session.Config.Providers = map[string]config.ProviderConfig{
					"vendor": {ProviderURL: providerURL + "/unexpected-provider/v1"},
				}
			})
	})
}

func testHufuPRReviewerSubmissions(t *testing.T, models []string, efforts map[string]string, repairStatus bool, configure ...func(*TeamSession, string)) {
	t.Helper()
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
			ReasoningEffort string `json:"reasoning_effort"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		wantEffort := efforts[request.Model]
		if wantEffort == "" || request.ReasoningEffort != wantEffort {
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
			var info fantasy.ToolInfo
			for _, tool := range request.Tools {
				if tool.Function.Name == submitResultToolName {
					info = fantasy.ToolInfo{Name: tool.Function.Name, Parameters: tool.Function.Parameters.Properties, Required: tool.Function.Parameters.Required}
				}
			}
			assertPRReviewerPrompt(t, request.Messages, info)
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
			if request.Model == models[1] {
				submission := `{"status":"completed_with_gaps","summary":"Reviewed the assigned source part"}`
				if repairStatus {
					submission = reviewerSubmission(t, TaskResultStatusSuccess, limitations)
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, submission, int64(turn))
				return
			}
			writePRCoordinatorTool(t, w, request.Model, submitResultToolName, reviewerSubmission(t, TaskResultStatusSuccess, []string{}), int64(turn))
			return
		case 3:
			messages := string(request.Messages)
			if request.Model != models[1] {
				t.Error("unexpected correction for primary reviewer")
			}
			if repairStatus {
				for _, want := range append([]string{"/status", TaskResultStatusCompletedWithGaps, "review-call-1", "review-call-2"}, limitations...) {
					if !strings.Contains(messages, want) {
						t.Errorf("status correction lost %q", want)
					}
				}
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
		wantCalls, wantStatus := 2, TaskResultStatusSuccess
		needsRepair := item.WorksetBinding.Bindings["review_model"] == selectors[1]
		if needsRepair {
			wantCalls, wantStatus = 3, TaskResultStatusCompletedWithGaps
		}
		if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.Status != wantStatus ||
			len(item.TypedResult.FilesRead) == 0 || settlements[item.ID] != wantCalls {
			t.Errorf("task %s did not settle as %s with observed reads in %d calls, status %s, calls %d", item.ID, wantStatus, wantCalls, item.Status, settlements[item.ID])
			continue
		}
		if needsRepair {
			var payload struct {
				Limitations []string `json:"limitations"`
			}
			if item.TypedResult.StructuredPayload == nil || json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload) != nil ||
				!slices.Equal(payload.Limitations, limitations) {
				t.Errorf("task %s limitations after repair = %q, want %q", item.ID, payload.Limitations, limitations)
			}
		}
	}
	if items != len(models) {
		t.Fatalf("review tasks = %d, want %d", items, len(models))
	}
}

func reviewerSubmission(t *testing.T, status string, limitations []string) string {
	t.Helper()
	raw, err := json.Marshal(limitations)
	if err != nil {
		t.Error(err)
	}
	return fmt.Sprintf(`{"status":%q,"summary":"Reviewed the assigned source part","structured_payload":{"report":"The reviewed diff has no actionable defect.","findings":[],"limitations":%s}}`, status, raw)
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
		jsonStringContent(`use status "success" when the array at canonical result path "/structured_payload/value/limitations" is empty and "completed_with_gaps" when it has items`),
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
}
