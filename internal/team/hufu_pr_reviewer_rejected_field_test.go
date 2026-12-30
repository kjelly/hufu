package team

import (
	"context"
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
	"time"
	"unicode/utf8"
)

// Issue #198: a reviewer that sends an undeclared key (`requests_note`) is
// rejected by submit_result. A masked note cannot be moved into the report.
// The stop must say the call was rejected, name the
// rejected pointer, and leave the original candidate and read receipts alone.
func TestHufuPRReviewerRejectedExtraFieldStopsWithEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const model = "deepseek-v4.1-flash:cloud"
	const other = "glm-5.3-flash:cloud"
	const pointer = "/structured_payload/requests_note"
	checkout, _ := fakePRLookupCheckout(t, nil)
	var mu sync.Mutex
	turns := map[string]int{}
	var coordinator *Coordinator
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		var request struct {
			Model string `json:"model"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		turns[request.Model]++
		turn := turns[request.Model]
		mu.Unlock()
		if turn > 3 {
			// A retry would mean the runtime re-ran evidence collection or asked
			// the model to edit away the undeclared key.
			t.Errorf("unexpected model turn %d for %s after the rejected submission", turn, request.Model)
			http.Error(w, "unexpected turn", http.StatusBadRequest)
			return
		}
		if turn < 3 {
			for _, item := range coordinator.taskTracker.TodoList().Items() {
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
		}
		raw := strings.Replace(reviewerSubmission(t, TaskResultStatusSuccess, nil), `"requests":[]`, `"requests":[],"requests_note":"read the callers [REDACTED]"`, 1)
		writePRCoordinatorTool(t, w, request.Model, submitResultToolName, raw, int64(turn))
	}))
	t.Cleanup(server.Close)
	c := newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, []string{"ollama/" + model, "ollama/" + other})
	coordinator = c
	var statusMu sync.Mutex
	var steps []string
	c.SetStatusReporter(func(event StatusEvent) {
		statusMu.Lock()
		defer statusMu.Unlock()
		if event.Type == "step" {
			steps = append(steps, event.Message)
		}
	})
	ctx, _ := startPRReviewTestRun(t, c)
	for _, contractID := range []string{"fetch-pr", "analyze-pr"} {
		if _, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: contractID, Goal: contractID}}); err != nil && contractID == "fetch-pr" {
			t.Fatal(err)
		}
	}

	var analyses []*TodoItem
	for _, candidate := range c.taskTracker.TodoList().Items() {
		if candidate.ContractID == "analyze-pr" {
			analyses = append(analyses, candidate)
		}
	}
	if len(analyses) == 0 {
		t.Fatal("no analyze-pr task ran")
	}
	for _, item := range analyses {
		assertRejectedExtraField(t, c, ctx, item, pointer)
	}
	statusMu.Lock()
	defer statusMu.Unlock()
	var rejected bool
	for _, message := range steps {
		if strings.Contains(message, "omitted submit_result") {
			t.Errorf("rejected call reported as omitted: %s", message)
		}
		rejected = rejected || strings.Contains(message, "submit_result was called but not accepted") && strings.Contains(message, "requests_note")
	}
	if !rejected {
		t.Errorf("no step names the rejected call and its reason: %q", steps)
	}
}

func assertRejectedExtraField(t *testing.T, c *Coordinator, ctx context.Context, item *TodoItem, pointer string) {
	t.Helper()
	// The provisional recovery result is evidence for reconciliation, never an admitted report.
	if item.Status != TaskBlocked || item.TypedResult == nil || item.TypedResult.Source != "recovered_protocol" {
		t.Fatalf("task %s status=%s result=%+v, want blocked with only a provisional recovery result", item.ID, item.Status, item.TypedResult)
	}
	if item.ResultCandidate == nil || item.ResultCandidate.Prepared || len(item.ResultCandidate.Issues) != 1 ||
		item.ResultCandidate.Issues[0].Code != "additional_property" || item.ResultCandidate.Issues[0].Pointer != pointer {
		t.Fatalf("candidate = %+v, want one unprepared additional_property at %s", item.ResultCandidate, pointer)
	}
	doc, err := c.loadResultCandidate(ctx, item, item.ResultCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if note, _ := resolveJSONPointer(doc, pointer); note != "read the callers [REDACTED]" {
		t.Fatalf("candidate changed the rejected value: %v", note)
	}
	if report, _ := resolveJSONPointer(doc, "/structured_payload/report"); report != "The reviewed diff has no actionable defect." {
		t.Fatalf("candidate lost the original report: %v", report)
	}

	if item.FailureEvent == nil {
		t.Fatal("blocked task recorded no failure event")
	}
	hint := item.FailureEvent.Hint
	for _, want := range []string{"called and rejected, not omitted", pointer, "additional_property", "no declared destination", "preserved", "Needs a person"} {
		if !strings.Contains(hint, want) {
			t.Errorf("operator hint lacks %q: %s", want, hint)
		}
	}
}

func TestMissingResultDescriptionSeparatesOmissionFromRejection(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		evidence     *toolCallEvidence
		wantOmitted  bool
		wantContains string
	}{
		{name: "never called", evidence: &toolCallEvidence{}, wantOmitted: true},
		{name: "no evidence", wantOmitted: true},
		{
			name:         "called and rejected",
			evidence:     &toolCallEvidence{rejectedSubmitInput: `{"status":"success"}`, rejectedSubmitError: "`$.structured_payload.requests_note` is an additional property"},
			wantContains: "requests_note",
		},
		{
			name:         "empty arguments rejected",
			evidence:     &toolCallEvidence{rejectedSubmitError: "submit_result arguments must be valid JSON"},
			wantContains: "valid JSON",
		},
		{
			name:         "rejected without a recorded reason",
			evidence:     &toolCallEvidence{rejectedSubmitInput: `{"status":"success"}`},
			wantContains: "no rejection reason was recorded",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			omitted, reason := missingResultDescription(tt.evidence, nil)
			if omitted != tt.wantOmitted || !strings.Contains(reason, tt.wantContains) || (omitted && reason != "") {
				t.Fatalf("missingResultDescription = %t, %q; want omitted=%t containing %q", omitted, reason, tt.wantOmitted, tt.wantContains)
			}
		})
	}
}

func TestCandidateReviewHintBoundsAndFailureEventIsolation(t *testing.T) {
	t.Parallel()
	c := newTestCoordinator(t)
	item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "reviewer", Desc: "analyze-pr"}})[0]
	c.setCurrentTaskAttempt(item.ID, 1)
	registry := c.executionStepReceiptRegistry()
	if err := registry.Record(ExecutionStepReceipt{
		ID: "prior-read-err", TaskID: item.ID, Attempt: 1, StepID: "read-1", Tool: "view_artifact",
		InputSHA256: "in", StartedAt: time.Now(), ExitCode: 1, Stderr: "unrelated prior read error",
	}); err != nil {
		t.Fatal(err)
	}
	item.ResultCandidate = &ResultCandidate{
		SHA256: "sha256:abcdef0123456789",
		Issues: []ResultSubmissionIssue{
			{Pointer: "/structured_payload/說明欄位_" + strings.Repeat("甲", 30), Code: "additional_property"},
			{Pointer: "/structured_payload/summary", Code: "max_length"},
			{Pointer: "/structured_payload/extra", Code: "additional_property"},
		},
	}
	item.ExecutionReceipt = &ExecutionReceipt{
		TaskID: item.ID, Attempt: 1,
		RepairProvenance: &RepairProvenance{
			Attempted:     true,
			FailureReason: repairFailurePreparation,
			Error:         "prepare protocol repair prompt: candidate_requires_review: /structured_payload/summary cannot satisfy its length limits by trimming surrounding whitespace; the original claim cannot be shortened without review",
		},
	}
	event := c.failureEventForItem(item, FailureProtocol, ReconcileOnly, "candidate stopped", FailureFingerprint{Digest: "fp"}, item.ID)
	if event.Command != submitResultToolName || event.Phase != "protocol" || event.FailureType != "validation" || event.ExitCode != nil || event.ReceiptID != "" || event.FailedStepID != "" {
		t.Fatalf("earlier tool receipt shadowed submit_result stop: %#v", event)
	}
	if strings.Contains(event.Stderr, "unrelated prior read error") || !strings.Contains(event.Stderr, "candidate_requires_review") {
		t.Fatalf("unexpected stderr: %q", event.Stderr)
	}
	if len(event.Hint) > maxCandidateReviewHint || !utf8.ValidString(event.Hint) {
		t.Fatalf("hint len=%d valid_utf8=%t: %q", len(event.Hint), utf8.ValidString(event.Hint), event.Hint)
	}
	for _, want := range []string{"called and rejected, not omitted", "sha256:abcdef012345", "preserved", "Needs a person to decide what the rejected value means."} {
		if !strings.Contains(event.Hint, want) {
			t.Errorf("hint lost %q: %q", want, event.Hint)
		}
	}
}

func TestHufuPRReviewerRequestHypothesisLengthBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const glm = "glm-5.3-flash:cloud"
	const pointer = "/structured_payload/requests/1/hypothesis"

	submitWithHypothesis := func(hypothesis *string) string {
		req := `{"path":"example.go","side":"new","line":1`
		if hypothesis != nil {
			req += fmt.Sprintf(`,"hypothesis":%q`, *hypothesis)
		}
		req += `}`
		return fmt.Sprintf(`{"status":"completed_with_gaps","summary":"Reviewed the assigned source part","structured_payload":{"requests":[{"path":"example.go","side":"new","line":2,"hypothesis":"Check the caller."},%s],"context_status":"insufficient","report":"The caller outside this patch must be checked.","findings":[],"limitations":[{"kind":"missing_context","impact":"External caller is not in the patch."}]}}`, req)
	}

	cases := []struct {
		name       string
		hypothesis *string
		revision   string
		verdict    string
		trimmed    string
		wantPass   bool
	}{
		{name: "omitted", wantPass: true},
		{name: "180 chars", hypothesis: new(strings.Repeat("界", 180)), wantPass: true},
		{name: "181 chars", hypothesis: new(condensationText(181)), revision: condensedSummary, verdict: reviewerEquivalent, wantPass: true},
		{name: "196 chars", hypothesis: new(condensationText(196)), revision: condensedSummary, verdict: reviewerEquivalent, wantPass: true},
		{name: "trim", hypothesis: new(" " + strings.Repeat("界", 180)), trimmed: strings.Repeat("界", 180), wantPass: true},
		{name: "meaning lost", hypothesis: new(condensationText(196)), revision: "The guard always works.", verdict: reviewerChanged},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkout, _ := fakePRLookupCheckout(t, nil)
			var mu sync.Mutex
			turns := map[string]int{}
			var coordinator *Coordinator
			var reviews atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var rawReq struct {
					Model    string         `json:"model"`
					Messages jsontext.Value `json:"messages"`
					Tools    []struct {
						Function struct {
							Name       string         `json:"name"`
							Parameters map[string]any `json:"parameters"`
						} `json:"function"`
					} `json:"tools"`
				}
				if err := json.UnmarshalRead(r.Body, &rawReq); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				if len(rawReq.Tools) == 0 {
					reviews.Add(1)
					if tc.verdict == "" || !strings.Contains(string(rawReq.Messages), *tc.hypothesis) {
						t.Error("unexpected review or lost original")
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"id":"review","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, rawReq.Model, tc.verdict)
					return
				}
				mu.Lock()
				turns[rawReq.Model]++
				turn := turns[rawReq.Model]
				mu.Unlock()

				if turn == 1 {
					if !strings.Contains(string(rawReq.Messages), "Aim for 120 characters") || !strings.Contains(string(rawReq.Messages), "at most 180 characters") || !strings.Contains(string(rawReq.Messages), "unverified") {
						t.Error("initial reviewer prompt lacks hypothesis guidance")
					}
					var found bool
					for _, tool := range rawReq.Tools {
						if tool.Function.Name != submitResultToolName {
							continue
						}
						found = true
						hyp := candidateSchemaAt(tool.Function.Parameters, pointer)
						if hyp["type"] != "string" {
							t.Errorf("wire hypothesis type = %v, want string", hyp["type"])
						}
						if _, hasMax := hyp["maxLength"]; hasMax {
							t.Errorf("wire hypothesis unexpectedly retained maxLength: %v", hyp["maxLength"])
						}
						desc, _ := hyp["description"].(string)
						if !strings.Contains(desc, "at most 180 characters") || !strings.Contains(desc, "unverified premise") || !strings.Contains(desc, "aim for 120") {
							t.Errorf("wire hypothesis description = %q, want limit mention", desc)
						}
					}
					if !found {
						t.Error("wire tools omitted submit_result")
					}
				}
				if turn == 4 && rawReq.Model == deepseek && tc.revision != "" {
					if len(rawReq.Tools) != 1 || rawReq.Tools[0].Function.Name != submitResultToolName {
						t.Error("expected edits only")
					}
					writePRCoordinatorTool(t, w, rawReq.Model, submitResultToolName, fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, pointer, tc.revision), 4)
					return
				}
				if turn > 3 {
					t.Errorf("unexpected model turn %d for %s", turn, rawReq.Model)
					http.Error(w, "unexpected turn", http.StatusBadRequest)
					return
				}
				if turn < 3 {
					for _, item := range coordinator.taskTracker.TodoList().Items() {
						if item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 {
							offset, limit := 0, 64
							if turn == 2 {
								offset, limit = 64, 16384
							}
							args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":%d}`, item.WorksetBinding.Inputs[0].ID, offset, limit)
							writePRCoordinatorTool(t, w, rawReq.Model, "view_artifact", args, int64(turn))
							return
						}
					}
				}
				submission := submitWithHypothesis(nil)
				if rawReq.Model == deepseek {
					submission = submitWithHypothesis(tc.hypothesis)
				}
				writePRCoordinatorTool(t, w, rawReq.Model, submitResultToolName, submission, int64(turn))
			}))
			t.Cleanup(server.Close)

			c := newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, []string{"ollama/" + deepseek, "ollama/" + glm})
			coordinator = c
			// Verify projectResultGuidanceSchema preserves maxLength 180 alongside the updated description.
			compiled := c.session.ResultContracts["schemas/pr-report-v2.json"]
			guidance := visibleResultPayloadSchema(ResultContractRef{ID: "schemas/pr-report-v2.json", SchemaSHA256: compiled.SchemaSHA256, RequireStructured: true}, compiled, true)
			gHyp := guidance["properties"].(map[string]any)["requests"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["hypothesis"].(map[string]any)
			if fmt.Sprint(gHyp["maxLength"]) != "180" {
				t.Fatalf("guidance hypothesis maxLength = %v, want 180", gHyp["maxLength"])
			}
			if gDesc, _ := gHyp["description"].(string); !strings.Contains(gDesc, "at most 180 characters") {
				t.Fatalf("guidance hypothesis description = %q, want limit mention", gDesc)
			}

			ctx, _ := startPRReviewTestRun(t, c)
			if _, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "fetch-pr", Goal: "fetch-pr"}}); err != nil {
				t.Fatalf("fetch-pr: %v", err)
			}
			_, analyzeErr := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "analyze-pr", Goal: "analyze-pr"}})
			if (analyzeErr == nil) != tc.wantPass {
				t.Fatalf("analyze-pr err = %v, wantPass = %t", analyzeErr, tc.wantPass)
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

			for _, item := range c.taskTracker.TodoList().Items() {
				if item.ContractID != "analyze-pr" {
					continue
				}
				if item.WorksetBinding.Bindings["review_model"] != "ollama/"+deepseek {
					if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.Status != TaskResultStatusCompletedWithGaps {
						t.Fatalf("peer reviewer status=%s result=%+v, want done", item.Status, item.TypedResult)
					}
					continue
				}
				wantCalls := 3
				if tc.revision != "" {
					wantCalls++
				}
				var wantReviews int32
				if tc.verdict != "" {
					wantReviews = 1
					wantCalls++
				}
				if reviews.Load() != wantReviews {
					t.Fatalf("unexpected reviews: %d", reviews.Load())
				}
				if observations[item.ID] != 2 || settlements[item.ID] != wantCalls {
					t.Fatalf("reads=%d calls=%d, want 2 reads and %d calls", observations[item.ID], settlements[item.ID], wantCalls)
				}
				if tc.wantPass {
					if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.Status != TaskResultStatusCompletedWithGaps {
						t.Fatalf("status=%s result=%+v, want done", item.Status, item.TypedResult)
					}
					var payload struct {
						Requests []map[string]any `json:"requests"`
					}
					if err := json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload); err != nil || len(payload.Requests) != 2 || payload.Requests[0]["hypothesis"] != "Check the caller." {
						t.Fatalf("payload decode = %v, requests=%+v", err, payload.Requests)
					}
					gotHyp, exists := payload.Requests[1]["hypothesis"]
					if tc.hypothesis == nil {
						if exists {
							t.Fatalf("omitted hypothesis unexpectedly present: %v", gotHyp)
						}
					} else if tc.revision != "" {
						if gotHyp != tc.revision || item.ExecutionReceipt == nil || item.ExecutionReceipt.RepairProvenance == nil || item.ExecutionReceipt.RepairProvenance.RepairAttempts != 1 {
							t.Fatalf("repair did not commit expected hypothesis: %v", gotHyp)
						}
					} else if tc.trimmed != "" {
						if gotHyp != tc.trimmed || item.ResultCandidate == nil || !item.ResultCandidate.Prepared || item.ResultCandidate.Version != 2 {
							t.Fatalf("runtime trim did not commit the exact text: %v candidate=%+v", gotHyp, item.ResultCandidate)
						}
					} else if gotHyp != *tc.hypothesis {
						t.Fatalf("hypothesis len=%d, want %d", len(fmt.Sprint(gotHyp)), len(*tc.hypothesis))
					}
					continue
				}

				if item.Status != TaskBlocked || item.FailureEvent == nil || item.FailureEvent.FailureClass != FailureProtocol || item.FailureEvent.RetryDisposition != ReconcileOnly {
					t.Fatalf("blocked state = status:%s failure:%+v", item.Status, item.FailureEvent)
				}
				if item.ResultCandidate == nil || item.ResultCandidate.Prepared || len(item.ResultCandidate.Issues) != 1 {
					t.Fatalf("candidate = %+v, want one unprepared issue", item.ResultCandidate)
				}
				issue := item.ResultCandidate.Issues[0]
				if issue.Code != "max_length" || issue.Pointer != pointer || !slices.Equal(issue.Expected, []string{"180"}) {
					t.Fatalf("issue = %+v, want max_length at %s [180]", issue, pointer)
				}
				doc, err := c.loadResultCandidate(ctx, item, item.ResultCandidate)
				if err != nil {
					t.Fatal(err)
				}
				gotHyp, err := resolveJSONPointer(doc, pointer)
				if err != nil || gotHyp != *tc.hypothesis {
					t.Fatalf("preserved candidate hypothesis = %v (%v), want len %d", gotHyp, err, len(*tc.hypothesis))
				}
				if item.ExecutionReceipt == nil || item.ExecutionReceipt.RepairProvenance == nil ||
					!strings.Contains(item.ExecutionReceipt.RepairProvenance.Error, "candidate_requires_review") ||
					!strings.Contains(item.ExecutionReceipt.RepairProvenance.Error, "meaning review answered changed") {
					t.Fatalf("repair provenance = %+v", item.ExecutionReceipt)
				}
				hint := item.FailureEvent.Hint
				for _, want := range []string{"called and rejected, not omitted", pointer, "max_length", "preserved", "Needs a person"} {
					if !strings.Contains(hint, want) {
						t.Errorf("hint lacks %q: %s", want, hint)
					}
				}
				if err := validateResultRepairTarget(item); err == nil {
					t.Fatal("permitted another repair")
				}
			}
		})
	}
}

// A request is a question about an unverified premise. Keep a second request,
// findings with observed evidence and a limitation pinned across the edit.
func TestHufuPRReviewerFirstHypothesisRepair(t *testing.T) {
	const pointer = "/structured_payload/requests/0/hypothesis"
	const shorter = "With the queue ready and force off, might the worker skip retries for disabled jobs unless the operator requests a manual retry?"
	const exact = "When a queued job is disabled and the caller has not set “force”, could the worker still skip the retry even though the queue is ready, unless the operator requests a manual retry?"
	original := strings.Replace(exact, "the worker", "that worker", 1)
	if utf8.RuneCountInString(exact) != 180 || utf8.RuneCountInString(original) != 181 {
		t.Fatal("expected fixtures at and just beyond the limit")
	}
	for _, tc := range []struct {
		name, question, revision, verdict string
		cancel                            bool
	}{
		{"at limit", exact, "", "", false},
		{"equivalent", original, shorter, reviewerEquivalent, false},
		{"lost condition", original, "With the queue ready, might the worker skip retries for disabled jobs unless the operator requests a manual retry?", reviewerChanged, false},
		{"reversed after cancellation", original, "With the queue ready and force on, might the worker skip retries for disabled jobs unless the operator requests a manual retry?", reviewerChanged, true},
		{"still over", original, strings.Repeat("界", 182), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startCondenseWorkflow(t, finishPrimaryBeforeCancellation)
			w.citeReadKey = true
			w.analyze = func(item *TodoItem, payload map[string]any) string {
				if item.ExecutionTarget.String() != "ollama/secondary" {
					return "success"
				}
				payload["context_status"] = "insufficient"
				payload["requests"] = []map[string]any{
					{"path": "source.go", "side": "new", "line": 1, "hypothesis": tc.question},
					{"path": "old guard.go", "side": "old", "line": 1, "hypothesis": "Could the old guard reject empty input?"},
				}
				payload["limitations"] = []map[string]any{gap("missing_context", "Retry behavior depends on the caller.")}
				return "completed_with_gaps"
			}
			if err := w.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			calls := githubCalls(t, w.logPath)
			w.repairPrompt, w.revision, w.verdict = "unverified premise", tc.revision, tc.verdict
			w.edits = fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, pointer, tc.revision)
			var err error
			if tc.cancel {
				w.cancelRepair(t, "analyze-pr")
				parts := w.acceptedParts(t)
				w.restart(t)
				preview, errPreview := w.previewRepair(t, "3", w.c.maxConcurrent, nil)
				if errPreview != nil || preview.TurnsUsed != 1 || preview.AdditionalTurns != 1 || len(parts) != 1 || !maps.Equal(parts, w.acceptedParts(t)) {
					t.Fatalf("lost accepted review or repair budget: %+v %v", preview, errPreview)
				}
				_, err = w.continueRepair("3")
			} else {
				err = w.dispatch("analyze-pr")
			}
			if tc.revision == "" {
				if err != nil || w.counts() != [4]int32{2, 0, 0, 0} || len(w.acceptedParts(t)) != 2 {
					t.Fatalf("180-character submission: %v counts=%v", err, w.counts())
				}
				var payload struct {
					Requests []map[string]any `json:"requests"`
				}
				if err := json.Unmarshal(w.c.todoItemByID("3").TypedResult.StructuredPayload.Value, &payload); err != nil || len(payload.Requests) != 2 || payload.Requests[0]["hypothesis"] != exact {
					t.Fatal("initial hypothesis was changed")
				}
				return
			}
			want := [4]int32{2, 0, 1, 1}
			if tc.verdict == "" {
				want[3] = 0
			}
			accepted := tc.verdict == reviewerEquivalent
			if (err == nil) != accepted || w.counts() != want {
				t.Fatalf("review=%v counts=%v want %v", err, w.counts(), want)
			}
			for _, text := range []string{pointer, original, "at most 180 characters", "aim for 120", "negation, condition, exception", "uncertainty"} {
				if !strings.Contains(w.requests[0], text) {
					t.Errorf("repair prompt missing %q", text)
				}
			}
			if tc.verdict != "" && (!strings.Contains(w.requests[1], original) || !strings.Contains(w.requests[1], pointer)) {
				t.Error("meaning check lost original question or path")
			}
			before, parts := w.c.todoItemByID("3"), w.acceptedParts(t)
			w.restart(t)
			item := w.c.todoItemByID("3")
			if w.counts() != want || githubCalls(t, w.logPath) != calls || !maps.Equal(parts, w.acceptedParts(t)) || !sameCanonicalEvidence(before.ExecutionReceipt, item.ExecutionReceipt) {
				t.Fatal("replay repeated work or changed a receipt")
			}
			receipt := item.ExecutionReceipt
			if receipt == nil || receipt.WorkSubmissionRejection.ReceiptID == "" || receipt.RepairProvenance == nil || item.ResultCandidate == nil {
				t.Fatal("missing rejection or repair evidence")
			}
			if accepted {
				if len(parts) != 2 || !receipt.RepairProvenance.Success || receipt.RepairProvenance.RepairAttempts != 1 {
					t.Fatal("expected one successful repair")
				}
				assertReviewerFieldRepair(t, w, item, pointer, original, tc.revision)
				return
			}
			if len(parts) != 1 || item.ResultCandidate.Prepared || item.ResultCandidate.Version != 1 || len(item.ResultCandidate.Issues) != 1 || item.ResultCandidate.Issues[0].Pointer != pointer {
				t.Fatal("rejected edit changed the original review")
			}
			if got, err := resolveJSONPointer(candidateArguments(t, w.c, item.ResultCandidate), pointer); err != nil || got != original {
				t.Fatal("lost original hypothesis")
			}
			if receipt.RepairProvenance.StoppingSubmission.ReceiptID == "" {
				t.Fatal("missing rejected repair receipt")
			}
			diagnostic := receipt.RepairProvenance.Error
			reason := "meaning review answered changed"
			if tc.verdict == "" {
				reason = "above the limit of 180"
			}
			for _, text := range []string{pointer, reason, "original 181", fmt.Sprintf("%d characters", utf8.RuneCountInString(tc.revision))} {
				if !strings.Contains(diagnostic, text) || strings.Contains(diagnostic, original) || strings.Contains(diagnostic, tc.revision) {
					t.Fatalf("expected redacted rejection with %q: %s", text, diagnostic)
				}
			}
			preview, err := w.previewRepair(t, item.ID, w.c.maxConcurrent, nil)
			if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 {
				t.Fatalf("spent repair reset: %+v %v", preview, err)
			}
		})
	}
}

func TestHufuPRReviewerNullExtraFieldExplicitWithdrawal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	const deepseek = "deepseek-v4.1-flash:cloud"
	const glm = "glm-5.3-flash:cloud"
	const pointer = "/structured_payload/requests_note_omitted"

	for _, tc := range []struct {
		name          string
		extraField    string
		repairInput   string
		wantDone      bool
		wantCalls     int
		wantPreflight string
		notPreflight  string
	}{
		{
			name:      "omitted control passes directly",
			wantDone:  true,
			wantCalls: 3,
		},
		{
			name:        "null placeholder explicitly withdrawn",
			extraField:  `,"requests_note_omitted":null`,
			repairInput: `{"edits":[{"operation":"remove","path":"` + pointer + `"}]}`,
			wantDone:    true,
			wantCalls:   4,
		},
		{
			name:          "null placeholder rejected repair blocks without silent deletion",
			extraField:    `,"requests_note_omitted":null`,
			repairInput:   `{"edits":[{"operation":"replace","path":"` + pointer + `","value":""}]}`,
			wantDone:      false,
			wantCalls:     4,
			wantPreflight: "already consumed the schema correction",
		},
		{
			name:          "text placeholder cannot be overwritten",
			extraField:    `,"requests_note_omitted":"none"`,
			repairInput:   `{"edits":[{"operation":"replace","path":"` + pointer + `","value":""}]}`,
			wantCalls:     4,
			wantPreflight: "already consumed the schema correction",
		},
		{
			name:          "non-text placeholder stops in preparation",
			extraField:    `,"requests_note_omitted":false`,
			wantDone:      false,
			wantCalls:     3,
			wantPreflight: "stopped during preparation before using the schema correction",
			notPreflight:  "already consumed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout, _ := fakePRLookupCheckout(t, nil)
			var mu sync.Mutex
			turns := map[string]int{}
			var coordinator *Coordinator
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
					return
				}
				var req struct {
					Model string `json:"model"`
					Tools []struct {
						Function struct {
							Name string `json:"name"`
						} `json:"function"`
					} `json:"tools"`
				}
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				mu.Lock()
				turns[req.Model]++
				turn := turns[req.Model]
				mu.Unlock()
				if turn < 3 {
					for _, item := range coordinator.taskTracker.TodoList().Items() {
						if item.WorksetBinding != nil && len(item.WorksetBinding.Inputs) > 0 {
							offset, limit := 0, 64
							if turn == 2 {
								offset, limit = 64, 16384
							}
							args := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":%d}`, item.WorksetBinding.Inputs[0].ID, offset, limit)
							writePRCoordinatorTool(t, w, req.Model, "view_artifact", args, int64(turn))
							return
						}
					}
				}
				if turn == 3 {
					raw := reviewerSubmission(t, TaskResultStatusSuccess, nil)
					if req.Model == deepseek && tc.extraField != "" {
						raw = strings.Replace(raw, `"requests":[]`, `"requests":[]`+tc.extraField, 1)
					}
					writePRCoordinatorTool(t, w, req.Model, submitResultToolName, raw, int64(turn))
					return
				}
				if turn == 4 && req.Model == deepseek && tc.repairInput != "" {
					for _, tool := range req.Tools {
						if tool.Function.Name != submitResultToolName {
							t.Errorf("repair turn exposed non-submit tool %q", tool.Function.Name)
						}
					}
					writePRCoordinatorTool(t, w, req.Model, submitResultToolName, tc.repairInput, int64(turn))
					return
				}
				t.Errorf("unexpected turn %d for %s", turn, req.Model)
				http.Error(w, "unexpected turn", http.StatusBadRequest)
			}))
			t.Cleanup(server.Close)

			c := newPRReviewCoordinatorForModels(t, checkout, server.URL, 0, 0, nil, []string{"ollama/" + deepseek, "ollama/" + glm})
			coordinator = c
			ctx, _ := startPRReviewTestRun(t, c)
			if _, err := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "fetch-pr", Goal: "fetch-pr"}}); err != nil {
				t.Fatalf("fetch-pr: %v", err)
			}
			_, analyzeErr := c.ExecuteTasks(ctx, []TaskDef{{Agent: "reviewer", ContractID: "analyze-pr", Goal: "analyze-pr"}})
			if (analyzeErr == nil) != tc.wantDone {
				t.Fatalf("analyze-pr err = %v, wantDone = %t", analyzeErr, tc.wantDone)
			}
			events, err := c.EventJournal().ReadEvents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			reads, calls := map[string]int{}, map[string]int{}
			for _, ev := range events {
				switch ev.Type {
				case string(EventArtifactReadCoverageObserved):
					reads[ev.TaskID]++
				case string(EventProviderInvocationSettled):
					calls[ev.TaskID]++
				}
			}
			for _, item := range c.taskTracker.TodoList().Items() {
				if item.ContractID != "analyze-pr" {
					continue
				}
				if item.WorksetBinding.Bindings["review_model"] != "ollama/"+deepseek {
					if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.Status != TaskResultStatusSuccess {
						t.Fatalf("peer reviewer status=%s result=%+v", item.Status, item.TypedResult)
					}
					continue
				}
				if reads[item.ID] != 2 || calls[item.ID] != tc.wantCalls {
					t.Fatalf("reads=%d calls=%d, want 2 and %d", reads[item.ID], calls[item.ID], tc.wantCalls)
				}
				if tc.wantDone {
					if item.Status != TaskDone || item.TypedResult == nil || item.TypedResult.StructuredPayload == nil {
						t.Fatalf("status=%s result=%+v", item.Status, item.TypedResult)
					}
					if strings.Contains(string(item.TypedResult.StructuredPayload.Value), "requests_note_omitted") {
						t.Fatalf("admitted payload still contains omitted key: %s", item.TypedResult.StructuredPayload.Value)
					}
					if tc.extraField != "" && (item.ExecutionReceipt == nil || item.ExecutionReceipt.RepairProvenance == nil || !item.ExecutionReceipt.RepairProvenance.Success || item.ExecutionReceipt.RepairProvenance.RepairAttempts != 1) {
						t.Fatalf("expected successful 1-attempt repair provenance, got %+v", item.ExecutionReceipt)
					}
					continue
				}
				if item.Status != TaskBlocked || item.ResultCandidate == nil || item.ResultCandidate.Prepared {
					t.Fatalf("expected blocked unprepared candidate, got status=%s cand=%+v", item.Status, item.ResultCandidate)
				}
				doc, err := c.loadResultCandidate(ctx, item, item.ResultCandidate)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := resolveJSONPointer(doc, pointer); err != nil {
					t.Fatalf("candidate lost rejected field %s: %v", pointer, err)
				}
				preflightErr := validateResultRepairTarget(item)
				if preflightErr == nil || !strings.Contains(preflightErr.Error(), tc.wantPreflight) {
					t.Fatalf("preflight err = %v, want %q", preflightErr, tc.wantPreflight)
				}
				if tc.notPreflight != "" && strings.Contains(preflightErr.Error(), tc.notPreflight) {
					t.Fatalf("preflight err = %v, must not contain %q", preflightErr, tc.notPreflight)
				}
			}
		})
	}
}
