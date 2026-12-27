package team

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestHufuPRReviewerStringifiedUnescapedQuotesStopsSafely(t *testing.T) {
	testReviewerPayloadFraming(t, "unescaped quotes")
}

func TestHufuPRReviewerPayloadFraming(t *testing.T) {
	for _, fault := range []string{"missing separator", "trailing data", "exhausted"} {
		t.Run(fault, func(t *testing.T) { testReviewerPayloadFraming(t, fault) })
	}
}

func testReviewerPayloadFraming(t *testing.T, fault string) {
	t.Helper()
	wantStop := fault == "unescaped quotes" || fault == "exhausted"
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const glm = "glm-5.3-flash:cloud"
	const secretNote = "secret-review-note"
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
						Properties map[string]struct {
							Type string `json:"type"`
						} `json:"properties"`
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
		case 3, 4:
			if len(request.Tools) != 1 || request.Tools[0].Function.Name != submitResultToolName || request.Tools[0].Function.Parameters.Properties["structured_payload"].Type != "object" {
				t.Errorf("turn %d expected only submit_result with object payload", turn)
			}
			if turn > 3 && (!strings.Contains(string(request.Messages), "package example") || !strings.Contains(string(request.Messages), "byte ")) {
				t.Error("result repair lost evidence or error location")
			}
			if request.Model == deepseek && (turn == 3 || fault == "exhausted") {
				bad := `{"status":"success","summary":"Reviewed the assigned source part","structured_payload":"{\"requests\":[],\"context_status\":\"sufficient\",\"report\":\"` + secretNote + ` case \"$*\" in\",\"findings\":[],\"limitations\":[]}"}`
				if fault != "unescaped quotes" {
					payload := `{"requests":[],"context_status":"sufficient","report":"Reviewed","findings":[],"limitations":[]}`
					if fault == "missing separator" {
						payload = strings.Replace(payload, `,"findings"`, ` "findings"`, 1)
					} else {
						payload += " extra"
					}
					bad = fmt.Sprintf(`{"status":"success","summary":"Reviewed the assigned source part","structured_payload":%q}`, payload)
				}
				writePRCoordinatorTool(t, w, request.Model, submitResultToolName, bad, int64(turn))
				return
			}
			valid := `{"status":"success","summary":"Reviewed the assigned source part","structured_payload":{"requests":[],"context_status":"sufficient","report":"Reviewed shell snippet: case \"$*\" in","findings":[],"limitations":[]}}`
			writePRCoordinatorTool(t, w, request.Model, submitResultToolName, valid, int64(turn))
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
	if _, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "fetch-pr", Goal: "fetch-pr"}}); err != nil {
		t.Fatalf("fetch-pr: %v", err)
	}
	if _, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "analyze-pr", Goal: "analyze-pr"}}); (err != nil) != wantStop {
		t.Fatalf("analyze-pr error = %v, want stop %v", err, wantStop)
	}
	events, err := c.EventJournal().ReadEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	observations, settlements := map[string]int{}, map[string]int{}
	for _, event := range events {
		switch event.Type {
		case string(EventArtifactReadCoverageObserved):
			observations[event.TaskID]++
		case string(EventProviderInvocationSettled):
			settlements[event.TaskID]++
		}
	}
	reviewers := 0
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ContractID != "analyze-pr" {
			continue
		}
		reviewers++
		if item.WorksetBinding.Bindings["review_model"] == selectors[0] && fault != "unescaped quotes" {
			proof := item.ExecutionReceipt.RepairProvenance
			if proof == nil || proof.Success == wantStop || proof.RepairAttempts != 1 || settlements[item.ID] != 4 || observations[item.ID] != 2 || item.ResultCandidate != nil {
				t.Fatalf("repair = %+v, calls = %d, reads = %d", proof, settlements[item.ID], observations[item.ID])
			}
			if wantStop {
				if item.Status != TaskBlocked || proof.FailureReason != RepairFailureInvalidSchema || proof.StoppingSubmission.ReceiptID == "" {
					t.Fatalf("status %s, proof %+v", item.Status, proof)
				}
				continue
			}
		} else if item.WorksetBinding.Bindings["review_model"] == selectors[0] {
			if item.Status != TaskBlocked || item.FailureEvent == nil || item.FailureEvent.FailureClass != FailureProtocol ||
				item.ResultCandidate != nil || observations[item.ID] != 2 || settlements[item.ID] != 3 {
				t.Fatalf("blocked reviewer task state: status=%s failure=%+v candidate=%v reads=%d calls=%d", item.Status, item.FailureEvent, item.ResultCandidate != nil, observations[item.ID], settlements[item.ID])
			}
			prov := item.ExecutionReceipt.RepairProvenance
			if prov == nil || prov.FailureReason != RepairFailureSource || prov.Error != unparseableStringRuntimePayload ||
				strings.Contains(prov.Error, secretNote) || strings.Contains(prov.Error, "$*") {
				t.Fatalf("unexpected repair provenance: %+v", prov)
			}
			if validateResultRepairTarget(item) == nil {
				t.Fatal("unparseable stringified payload unexpectedly allowed repair")
			}
			if grant, grantErr := c.directRepairGrant(ctx, item); grant != nil || grantErr == nil {
				t.Fatalf("unexpected repair grant for unparseable stringified payload: %+v, %v", grant, grantErr)
			}
			continue
		}
		if item.WorksetBinding.Bindings["review_model"] == selectors[1] && settlements[item.ID] != 3 {
			t.Fatal("completed sibling reran")
		}
		if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.Status != TaskResultStatusSuccess || observations[item.ID] != 2 {
			t.Fatalf("valid reviewer task failed: status=%s result=%+v reads=%d", item.Status, item.TypedResult, observations[item.ID])
		}
		var payload struct {
			Report string `json:"report"`
		}
		if err := json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload); err != nil || !strings.Contains(payload.Report, `case "$*" in`) {
			t.Fatalf("valid reviewer report lost escaped shell quotes: %v %+v", err, payload)
		}
	}
	if reviewers != 2 {
		t.Fatalf("got %d reviewer tasks, want 2", reviewers)
	}
}
