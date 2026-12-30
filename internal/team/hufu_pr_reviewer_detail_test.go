package team

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

const shorterDetail = "Without the guard, an empty quote can match every line as a substring unless the caller rejects it. Other callers were not checked."

func assertReviewerDetailGuidance(t *testing.T, text string) {
	t.Helper()
	for _, want := range []string{"aim for 600", "at most 1200 characters", "remove repetition and filler", "trigger, cause and impact", "negations, exceptions, uncertainty and limitations"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing reviewer detail guidance %q", want)
		}
	}
}

func longReviewerDetail(length int) string {
	const claim = "If the guard is absent, an empty quote may match every line because it is a substring of every line, unless the caller rejects it. Other callers were not checked. "
	return claim + strings.Repeat("理", length-len(claim))
}

func startReviewerDetail(t *testing.T, index int, detail string, configure ...func(*TeamSession)) *condenseWorkflow {
	t.Helper()
	w := startCondenseWorkflow(t, configure...)
	w.citeReadKey = true
	w.analyze = func(item *TodoItem, payload map[string]any) string {
		if item.ExecutionTarget.String() == "ollama/secondary" {
			findings := payload["findings"].([]map[string]any)
			findings[0], findings[index] = findings[index], findings[0]
			findings[index]["detail"] = detail
		}
		return "success"
	}
	if err := w.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	w.repairPrompt = "at most 1200 characters"
	return w
}

func TestHufuPRReviewerDetailLength(t *testing.T) {
	exact := longReviewerDetail(1200)
	for _, tc := range []struct {
		name, original, revision, verdict, refusal string
		index                                      int
		other, blocked, runtime                    bool
	}{
		{name: "at limit", original: exact},
		{name: "trim only", original: " " + exact, revision: exact, runtime: true},
		{name: "one over", index: 1, original: longReviewerDetail(1201), revision: shorterDetail, verdict: reviewerEquivalent},
		{name: "sixteen over", original: longReviewerDetail(1216), revision: shorterDetail, verdict: reviewerEquivalent},
		{name: "still over", original: longReviewerDetail(1450), revision: shorterDetail + strings.Repeat("理", 1365-len(shorterDetail)), refusal: "above the limit of 1200", blocked: true},
		{name: "cut off", original: longReviewerDetail(1216), revision: exact, refusal: "truncates the original text", blocked: true},
		{name: "lost exception", index: 1, original: longReviewerDetail(1216), revision: strings.Replace(shorterDetail, " unless the caller rejects it", "", 1), verdict: reviewerChanged, refusal: "meaning review answered changed", blocked: true},
		{name: "changed severity", original: longReviewerDetail(1216), revision: shorterDetail, other: true, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pointer := fmt.Sprintf("/structured_payload/findings/%d/detail", tc.index)
			w := startReviewerDetail(t, tc.index, tc.original)
			calls := githubCalls(t, w.logPath)
			edits := []any{replaceEdit(pointer, tc.revision)}
			if tc.other {
				edits = append(edits, replaceEdit("/structured_payload/findings/0/severity", "error"))
			}
			raw, err := json.Marshal(map[string]any{"edits": edits})
			if err != nil {
				t.Fatal(err)
			}
			w.edits, w.revision, w.verdict = string(raw), tc.revision, tc.verdict
			want := [4]int32{2, 0, 0, 0}
			// Surrounding whitespace has one admissible edit, which the
			// runtime applies without asking the reviewer.
			if tc.revision != "" && !tc.runtime {
				want[2] = 1
			}
			if tc.verdict != "" {
				want[3] = 1
			}
			err = w.dispatch("analyze-pr")
			item := w.c.todoItemByID("3")
			if (err != nil) != tc.blocked || w.counts() != want || item == nil {
				t.Fatalf("review=%v counts=%v want %v", err, w.counts(), want)
			}
			parts := w.acceptedParts(t)
			if want[2] == 1 {
				assertDetailRepairRequests(t, w, pointer, tc.original)
				w.restart(t)
				replayed := w.c.todoItemByID(item.ID)
				if !maps.Equal(parts, w.acceptedParts(t)) || w.counts() != want || githubCalls(t, w.logPath) != calls || !sameCanonicalEvidence(item.ExecutionReceipt, replayed.ExecutionReceipt) || replayed.ExecutionReceipt.WorkSubmissionRejection.ReceiptID == "" {
					t.Fatal("replay repeated work or changed original rejection")
				}
				item = replayed
			}
			if tc.blocked {
				if item.Status != TaskBlocked || len(parts) != 1 || item.ResultCandidate == nil || item.ResultCandidate.Version != 1 {
					t.Fatalf("refusal=%v parts=%v", err, parts)
				}
				provenance := item.ExecutionReceipt.RepairProvenance
				if provenance == nil || provenance.StoppingSubmission.ReceiptID == "" {
					t.Fatal("missing refused repair")
				}
				if tc.refusal != "" {
					diagnostic := provenance.Error
					if !strings.Contains(diagnostic, tc.refusal) || !strings.Contains(diagnostic, pointer) || !strings.Contains(diagnostic, fmt.Sprintf("%d characters", utf8.RuneCountInString(tc.revision))) {
						t.Fatalf("missing refusal reason, rejected path or revised length: %s", diagnostic)
					}
				}
				preview, err := w.previewRepair(t, item.ID, w.c.maxConcurrent, nil)
				if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 {
					t.Fatalf("spent repair reset: %+v %v", preview, err)
				}
				got, err := resolveJSONPointer(candidateArguments(t, w.c, item.ResultCandidate), pointer)
				if err != nil || got != tc.original {
					t.Fatal("lost rejected detail")
				}
				return
			}
			if len(parts) != 2 {
				t.Fatalf("accepted parts=%v", parts)
			}
			expected := tc.original
			if tc.revision != "" {
				expected = tc.revision
			}
			var payload struct{ Findings []struct{ Detail string } }
			if err := json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload); err != nil || len(payload.Findings) != 3 || payload.Findings[tc.index].Detail != expected {
				t.Fatalf("canonical findings=%v err=%v", payload, err)
			}
			if tc.verdict == "" {
				return
			}
			assertReviewerFieldRepair(t, w, item, pointer, tc.original, tc.revision)
			if err := w.dispatch("prepare-discovery"); err != nil {
				t.Fatal(err)
			}
			if tc.original == longReviewerDetail(1216) {
				w.integrate = func(_ *TodoItem, read string) (map[string]any, string, error) {
					if !strings.Contains(read, shorterDetail) || strings.Contains(read, tc.original) {
						t.Error("integration did not receive the corrected claim")
					}
					payload, err := prCounterEvidencePayload(w.c, read)
					return payload, "success", err
				}
				if err := w.dispatch("integrate-pr"); err != nil {
					t.Fatal(err)
				}
				w.finish(t)
				assertReviewerDetailHandoff(t, w, item.ID+"/0")
				assertPRPublicationCalls(t, w.logPath, false)
			}
		})
	}
}

func assertDetailRepairRequests(t *testing.T, w *condenseWorkflow, pointer, original string) {
	t.Helper()
	var req struct{ Model string }
	if json.Unmarshal([]byte(w.requests[0]), &req) != nil || req.Model != "secondary" {
		t.Fatal("repair did not use the original reviewer")
	}
	assertReviewerDetailGuidance(t, w.requests[0])
	for _, request := range w.requests {
		if !strings.Contains(request, pointer) || !strings.Contains(request, original) {
			t.Fatal("repair or meaning check omitted the original detail or its path")
		}
	}
}

func assertReviewerDetailHandoff(t *testing.T, w *condenseWorkflow, candidateID string) {
	t.Helper()
	found := false
	for _, task := range w.c.taskTracker.TodoList().Items() {
		if task.ContractID != "verify-findings" {
			continue
		}
		for _, ref := range task.WorksetBinding.Inputs {
			raw, err := readWholeArtifact(t, w.c, w.ctx, ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			var input struct {
				Candidate struct {
					ID      string
					Finding struct{ Detail string }
				}
			}
			if err := json.Unmarshal([]byte(raw), &input); err != nil {
				t.Fatal(err)
			}
			if input.Candidate.ID == candidateID {
				found = true
				if input.Candidate.Finding.Detail != shorterDetail {
					t.Fatal("verifier lost the corrected detail")
				}
			}
		}
	}
	// The report records the verifier's disposition, not the reviewer's prose.
	completion, _ := w.item("finish-finding-review").TypedResult.RuntimeOutputs["review_completion"].(map[string]any)
	report, _ := completion["detail_report"].(string)
	if !found {
		t.Fatal("missing corrected candidate in verifier inputs")
	}
	for row := range strings.SplitSeq(report, "\n- **") {
		if strings.HasPrefix(row, "Empty quote may match**") && strings.Contains(row, "ollama/secondary") && strings.Contains(row, "The runtime guard rejects empty quotes") {
			return
		}
	}
	t.Fatal("missing independent refutation of the secondary reviewer's candidate")
}

func TestHufuPRReviewerDetailRepairRequiresOriginalSource(t *testing.T) {
	w := startReviewerDetail(t, 0, longReviewerDetail(1216), finishPrimaryBeforeCancellation)
	w.cancelRepair(t, "analyze-pr")
	parts, calls := w.acceptedParts(t), githubCalls(t, w.logPath)
	w.restart(t)
	stopped := w.c.todoItemByID("3")
	if len(parts) != 1 || stopped.ResultCandidate == nil {
		t.Fatal("missing accepted part or rejected review")
	}
	valid, err := w.previewRepair(t, stopped.ID, w.c.maxConcurrent, nil)
	if err != nil || valid.Disposition != RecoveryRepairSubmission {
		t.Fatalf("valid preview=%+v err=%v", valid, err)
	}
	invalid, err := w.previewRepair(t, stopped.ID, w.c.maxConcurrent, func(source *ResumeSource) {
		todoItemByID(source.Session.Tasks, stopped.ID).ResultCandidate.SHA256 = strings.Repeat("0", 64)
	})
	if err != nil || invalid.Disposition != RecoveryBlocked || invalid.AdditionalTurns != 0 || len(invalid.Checks) != 1 || invalid.Checks[0].Code != "sources" {
		t.Fatalf("invalid preview=%+v err=%v", invalid, err)
	}
	if !maps.Equal(parts, w.acceptedParts(t)) || w.counts() != [4]int32{2, 0, 0, 0} || githubCalls(t, w.logPath) != calls {
		t.Fatal("source check repeated work")
	}
}

func assertReviewerFieldRepair(t *testing.T, w *condenseWorkflow, replayed *TodoItem, pointer, submitted, revision string) {
	t.Helper()
	events, err := w.c.EventStore().ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	var original ResultCandidate
	for _, event := range events {
		if event.Type == string(EventTaskResultCandidate) && event.TaskID == replayed.ID {
			if err := json.Unmarshal(event.Payload, &original); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if len(original.Issues) != 1 || original.Issues[0].Code != "max_length" || original.Issues[0].Pointer != pointer || replayed.ResultCandidate.ParentSHA256 != original.SHA256 {
		t.Fatalf("candidate history=%+v", original)
	}
	before := candidateArguments(t, w.c, &original)
	if got, err := resolveJSONPointer(before, pointer); err != nil || got != submitted {
		t.Fatal("original field lost")
	}
	if replaceJSONPointer(before, fixedCollectionPointerTokens(pointer), revision) != nil || !reflect.DeepEqual(before, candidateArguments(t, w.c, replayed.ResultCandidate)) {
		t.Fatal("repair changed another field")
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
