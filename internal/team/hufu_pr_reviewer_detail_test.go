package team

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"
)

const reviewerDetailPath = "/structured_payload/findings/0/detail"
const shorterDetail = "Without the guard, an empty quote can match every line as a substring unless the caller rejects it. Other callers were not checked."

func longReviewerDetail(length int) string {
	const claim = "If the guard is absent, an empty quote may match every line because it is a substring of every line, unless the caller rejects it. Other callers were not checked. "
	return claim + strings.Repeat("理", length-len(claim))
}

func startReviewerDetail(t *testing.T, detail string, configure ...func(*TeamSession)) *condenseWorkflow {
	t.Helper()
	w := startCondenseWorkflow(t, configure...)
	w.analyze = func(item *TodoItem, payload map[string]any) string {
		if item.ExecutionTarget.String() == "ollama/secondary" {
			payload["findings"].([]map[string]any)[0]["detail"] = detail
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
		name, original, revision, verdict string
		other, blocked, runtime           bool
	}{
		{name: "at limit", original: exact},
		{name: "trim only", original: " " + exact, revision: exact, runtime: true},
		{name: "one over", original: longReviewerDetail(1201), revision: shorterDetail, verdict: reviewerEquivalent},
		{name: "sixteen over", original: longReviewerDetail(1216), revision: shorterDetail, verdict: reviewerEquivalent},
		{name: "still over", original: longReviewerDetail(1216), revision: longReviewerDetail(1201), blocked: true},
		{name: "cut off", original: longReviewerDetail(1216), revision: exact, blocked: true},
		{name: "lost exception", original: longReviewerDetail(1216), revision: "An empty quote always matches every line.", verdict: reviewerChanged, blocked: true},
		{name: "changed severity", original: longReviewerDetail(1216), revision: shorterDetail, other: true, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startReviewerDetail(t, tc.original)
			calls := githubCalls(t, w.logPath)
			edits := []any{replaceEdit(reviewerDetailPath, tc.revision)}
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
			if tc.revision == exact && !tc.blocked {
				w.repairPrompt = reviewerDetailPath
			}
			err = w.dispatch("analyze-pr")
			item := w.c.todoItemByID("3")
			if (err != nil) != tc.blocked || w.counts() != want || item == nil {
				t.Fatalf("review=%v counts=%v want %v", err, w.counts(), want)
			}
			parts := w.acceptedParts(t)
			if tc.blocked {
				if item.Status != TaskBlocked || len(parts) != 1 || item.ResultCandidate == nil || item.ResultCandidate.Version != 1 {
					t.Fatalf("refusal=%v parts=%v", err, parts)
				}
				got, err := resolveJSONPointer(candidateArguments(t, w.c, item.ResultCandidate), reviewerDetailPath)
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
			if err := json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload); err != nil || len(payload.Findings) != 3 || payload.Findings[0].Detail != expected {
				t.Fatalf("canonical findings=%v err=%v", payload, err)
			}
			if tc.verdict == "" {
				return
			}
			var req struct{ Model string }
			if json.Unmarshal([]byte(w.requests[0]), &req) != nil || req.Model != "secondary" || !strings.Contains(w.requests[1], tc.original) {
				t.Fatal("wrong reviewer or missing original in meaning check")
			}
			w.restart(t)
			replayed := w.c.todoItemByID(item.ID)
			if !maps.Equal(parts, w.acceptedParts(t)) || w.counts() != want || githubCalls(t, w.logPath) != calls || !sameCanonicalEvidence(item.ExecutionReceipt, replayed.ExecutionReceipt) || replayed.ExecutionReceipt.WorkSubmissionRejection.ReceiptID == "" {
				t.Fatal("replay repeated work or changed original rejection")
			}
			assertReviewerFieldRepair(t, w, replayed, reviewerDetailPath, tc.original, tc.revision)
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
				assertPRPublicationCalls(t, w.logPath, false)
			}
		})
	}
}

func TestHufuPRReviewerDetailRepairRequiresOriginalSource(t *testing.T) {
	w := startReviewerDetail(t, longReviewerDetail(1216), finishPrimaryBeforeCancellation)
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
