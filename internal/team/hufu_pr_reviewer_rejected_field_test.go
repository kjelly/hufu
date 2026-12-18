package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// Issue #198: a reviewer that sends an undeclared key (`requests_note`) is
// rejected by submit_result. The stop must say the call was rejected, name the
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
		raw := strings.Replace(reviewerSubmission(t, TaskResultStatusSuccess, nil), `"requests":[]`, `"requests":[],"requests_note":"read the callers"`, 1)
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
	if note, _ := resolveJSONPointer(doc, pointer); note != "read the callers" {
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
