package team

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

const orphanCitation = "/structured_payload/evidence"
const moveCitation = `{"edits":[{"operation":"move","from":"/structured_payload/evidence","path":"/structured_payload/findings/0/evidence"}]}`
const withdrawCitation = `{"edits":[{"operation":"remove","path":"/structured_payload/evidence"}]}`

func TestHufuPRReviewerEvidencePlacement(t *testing.T) {
	for _, tc := range []struct {
		name, edit, operation string
		blocked               bool
	}{
		{"nested citations", "", "", false},
		{"undeclared null", withdrawCitation, "remove", false},
		{"required citation", moveCitation, "move", false},
		{"invalid remove", withdrawCitation, "move", true},
		{"unknown source", moveCitation, "", true},
		{"too many references", moveCitation, "", true},
		{"optional destination", withdrawCitation, "", true},
		{"multiple owners", withdrawCitation, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note := gap("other", reviewerGapImpact)
			finding := map[string]any{"path": "source.go", "line": 1, "side": "new", "severity": "warning", "summary": "Lost value", "detail": "The new value drops the old one."}
			findings := []map[string]any{finding}
			if tc.name == "optional destination" {
				findings = []map[string]any{}
			}
			s := startStatusReview(t, "", []map[string]any{note}, findings, tc.edit)
			var source string
			s.beforeSubmit = func(item *TodoItem, request reviewerTurn) {
				payload := request.Tools[0].Function.Parameters.Properties["structured_payload"]
				if _, ok := payload.Properties["evidence"]; ok || payload.AdditionalProperties == nil || *payload.AdditionalProperties || !strings.Contains(string(request.Messages), "Never send `structured_payload.evidence`") {
					t.Error("expected closed payload and explicit citation placement guidance")
				}
				for _, name := range []string{"findings", "limitations"} {
					prop := payload.Properties[name]
					var row struct{ Properties map[string]json.RawMessage }
					if json.Unmarshal(prop.Items, &row) != nil || row.Properties["evidence"] == nil || !strings.Contains(prop.Description, "evidence") {
						t.Errorf("missing nested citation schema or guidance for %s", name)
					}
				}
				source = item.WorksetBinding.Inputs[0].ID
				note["evidence"] = []string{source}
				if tc.name == "nested citations" {
					return
				}
				s.payload["evidence"] = []string{source}
				switch tc.name {
				case "undeclared null":
					s.payload["evidence"] = nil
				case "optional destination", "multiple owners":
					delete(note, "evidence")
				default:
					delete(finding, "evidence")
					if tc.name == "too many references" {
						s.payload["evidence"] = []string{source, source, source, source, source}
					}
					if tc.name == "unknown source" {
						s.payload["evidence"] = []string{"ev_000000000000"}
					}
				}
			}
			s.beforeRepair = func(r reviewerTurn) {
				tool := r.Tools[0].Function
				var item struct {
					Properties map[string]struct{ Enum []string }
				}
				if json.Unmarshal(tool.Parameters.Properties["edits"].Items, &item) != nil || !slices.Equal(item.Properties["operation"].Enum, []string{tc.operation}) {
					t.Errorf("repair operations %v, want %s", item.Properties["operation"].Enum, tc.operation)
				}
				if !strings.Contains(string(r.Messages), orphanCitation) || !strings.Contains(tool.Description, tc.operation) {
					t.Error("repair missing source or operation")
				}
				if tc.operation == "move" && (strings.Contains(strings.ToLower(tool.Description), "remove") || strings.Contains(string(r.Messages), "Remove may") || !strings.Contains(string(r.Messages), "Lost value")) {
					t.Error("move guidance offered withdrawal or omitted the original entry")
				}
			}
			if err := s.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			calls := githubCalls(t, s.logPath)
			err := s.dispatch("analyze-pr")
			item := s.item("analyze-pr")
			wantRepairs := 0
			if tc.operation != "" {
				wantRepairs = 1
			}
			if s.submissions != 1 || s.parts.Load() != 1 || githubCalls(t, s.logPath) != calls || s.repairs != wantRepairs {
				t.Errorf("reads=%d submissions=%d repairs=%d err=%v", s.parts.Load(), s.submissions, s.repairs, err)
			}
			if tc.blocked {
				if err == nil || item.Status != TaskBlocked || item.ResultCandidate == nil || item.ResultCandidate.Prepared || item.ResultCandidate.Version != 1 {
					t.Fatalf("lost rejection: %v, %+v", err, item.ResultCandidate)
				}
				doc, loadErr := s.c.loadResultCandidate(s.ctx, item, item.ResultCandidate)
				if loadErr != nil || !sameCanonicalEvidence(doc["structured_payload"], s.payload) {
					t.Fatalf("changed rejected evidence: %v", loadErr)
				}
				if tc.operation == "" && (!strings.Contains(candidateReviewHint(item), orphanCitation) || !strings.Contains(candidateReviewHint(item), "additional_property")) {
					t.Errorf("missing rejection reason: %s", candidateReviewHint(item))
				}
				return
			}
			if err != nil || item.Status != TaskDone || item.TypedResult.Status != TaskResultStatusCompletedWithGaps {
				t.Fatalf("review failed: %v", err)
			}
			delete(s.payload, "evidence")
			finding["evidence"] = []string{source}
			s.assertPayloadKept(t, item.TypedResult)
		})
	}
}

func TestHufuPRReviewerCancelledEvidenceMove(t *testing.T) {
	w := startThreePartReview(t)
	w.citeReadKey = true
	var target, source string
	var want map[string]any
	w.analyze = func(item *TodoItem, payload map[string]any) string {
		if w.parts.Load() != 6 {
			return TaskResultStatusSuccess
		}
		target, source = item.ID, item.WorksetBinding.Inputs[0].ID
		finding := payload["findings"].([]map[string]any)[0]
		payload["findings"] = []map[string]any{finding}
		payload["evidence"] = finding["evidence"]
		delete(finding, "evidence")
		payload["limitations"] = []map[string]any{{"kind": "other", "impact": reviewerGapImpact, "evidence": []string{source}}}
		want = payload
		return TaskResultStatusCompletedWithGaps
	}
	if err := w.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	w.cancelRepair(t, "analyze-pr")
	parts, calls := w.acceptedParts(t), githubCalls(t, w.logPath)
	stopped := w.c.todoItemByID(target)
	if len(parts) != 5 || stopped == nil || stopped.ResultCandidate == nil || stopped.ExecutionReceipt == nil || len(stopped.ResultCandidate.Issues) != 2 || stopped.ResultCandidate.Issues[0].Pointer != orphanCitation {
		t.Fatalf("expected five accepted reviews and one misplaced citation, got %d and target %q", len(parts), target)
	}
	checkPeers := func() {
		t.Helper()
		accepted := w.acceptedParts(t)
		for id, receipt := range parts {
			if accepted[id] != receipt {
				t.Fatalf("replaced accepted review %s", id)
			}
		}
		if w.parts.Load() != 6 || githubCalls(t, w.logPath) != calls {
			t.Fatal("repeated evidence collection or reviewer work")
		}
	}
	w.restart(t)
	checkPeers()
	preview, err := w.previewRepair(t, target, w.c.maxConcurrent, nil)
	if err != nil || preview.TurnsUsed != 1 || preview.AdditionalTurns != 1 {
		t.Fatalf("lost repair budget: %+v %v", preview, err)
	}
	w.repairPrompt, w.edits = orphanCitation, moveCitation
	if n, err := w.continueRepair(target); err != nil || n != 1 || len(w.requests) != 1 {
		t.Fatalf("continued %d, requests %d: %v, provenance %+v", n, len(w.requests), err, w.c.todoItemByID(target).ExecutionReceipt.RepairProvenance)
	}
	repaired := w.c.todoItemByID(target)
	delete(want, "evidence")
	want["findings"].([]map[string]any)[0]["evidence"] = []string{source}
	(&statusReview{payload: want}).assertPayloadKept(t, repaired.TypedResult)
	w.restart(t)
	checkPeers()
	after := w.c.todoItemByID(target)
	if len(w.acceptedParts(t)) != 6 || !sameCanonicalEvidence(repaired.TypedResult, after.TypedResult) || !sameCanonicalEvidence(repaired.ExecutionReceipt, after.ExecutionReceipt) || after.ExecutionReceipt.TranscriptRef != stopped.ExecutionReceipt.TranscriptRef {
		t.Fatal("replay changed the repaired result or original read receipt")
	}
}

// A finding anchors the change. Only a request or a context row can
// locate additional source by text, even when the finding has a path.
func TestHufuPRReviewerMatchPlacement(t *testing.T) {
	for _, tc := range []struct {
		name              string
		count             int
		reverse, occupied bool
	}{
		{"single without context", 1, false, false},
		{"two without context", 2, false, false},
		{"two reversed", 2, true, false},
		{"occupied lookups", 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := []map[string]any{
				{"path": "source.go", "side": "new", "line": 1, "summary": "Unbounded call", "severity": "warning", "detail": "The child can wait forever.", "match": "func run("},
				{"path": "guard.go", "side": "old", "summary": "Guard removed", "severity": "error", "detail": "Empty input now reaches the caller.", "match": "func guard("},
			}
			findings = findings[:tc.count]
			if tc.reverse {
				slices.Reverse(findings)
			}
			s := startStatusReview(t, "", []map[string]any{}, findings, "")
			if tc.occupied {
				findings[0]["context"] = []map[string]any{{"path": "guard.go", "side": "old", "match": "func check("}}
				s.payload["context_status"] = "insufficient"
				s.payload["requests"] = []map[string]any{{"path": "source.go", "side": "new", "match": "func call("}}
			}
			if err := s.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			calls := githubCalls(t, s.logPath)
			err := s.dispatch("analyze-pr")
			item := s.item("analyze-pr")
			if err == nil || item.Status != TaskBlocked || s.parts.Load() != 1 || s.submissions != 1 || s.repairs != 0 || githubCalls(t, s.logPath) != calls {
				t.Fatalf("reads=%d submissions=%d repair calls=%d err=%v", s.parts.Load(), s.submissions, s.repairs, err)
			}
			candidate := item.ResultCandidate
			if candidate == nil || candidate.Prepared || candidate.Version != 1 || len(candidate.Issues) != tc.count {
				t.Fatalf("unexpected candidate: %+v", candidate)
			}
			for i, issue := range candidate.Issues {
				if issue.Code != "additional_property" || issue.Pointer != fmt.Sprintf("/structured_payload/findings/%d/match", i) {
					t.Errorf("wrong rejection: %+v", issue)
				}
			}
			proof := item.ExecutionReceipt.RepairProvenance
			if proof == nil || proof.Success || proof.RepairAttempts != 1 || proof.SubmissionReceiptID != "" || !strings.Contains(proof.Error, "candidate_requires_review") {
				t.Fatalf("expected one preparation stop: %+v", proof)
			}
			doc, err := s.c.loadResultCandidate(s.ctx, item, candidate)
			if err != nil || !sameCanonicalEvidence(doc["structured_payload"], s.payload) {
				t.Fatalf("lost or reassigned rejected data: %v", err)
			}
		})
	}
}

// Existing numbered lookups expose same-name fields but cannot accept a
// second locator. Keep the original claims through interruption and replay.
func TestHufuPRReviewerAmbiguousMatchRepair(t *testing.T) {
	w := startThreePartReview(t)
	var target string
	var want map[string]any
	w.analyze = func(item *TodoItem, payload map[string]any) string {
		if w.parts.Load() == 6 {
			target, want = item.ID, payload
			rows := payload["findings"].([]map[string]any)[:2]
			payload["findings"] = rows
			for i, row := range rows {
				row["line"] = i + 1
				row["match"] = fmt.Sprintf("func caller%d(", i)
				row["context"] = []map[string]any{{"path": "source.go", "line": i + 1, "side": "new"}}
			}
		}
		return TaskResultStatusSuccess
	}
	if err := w.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	calls := githubCalls(t, w.logPath)
	w.cancelRepair(t, "analyze-pr")
	parts := w.acceptedParts(t)
	stopped := w.c.todoItemByID(target)
	if len(parts) != 5 || stopped == nil || stopped.ResultCandidate == nil || len(stopped.ResultCandidate.Issues) != 2 || stopped.ExecutionReceipt == nil {
		t.Fatalf("expected five accepted reviews and two rejected matches on %q", target)
	}
	w.restart(t)
	preview, err := w.previewRepair(t, target, w.c.maxConcurrent, nil)
	if err != nil || preview.TurnsUsed != 1 || preview.AdditionalTurns != 1 {
		t.Fatalf("lost cancellation budget: %+v %v", preview, err)
	}
	w.repairPrompt = "/structured_payload/findings/0/match"
	w.edits = `{"edits":[{"operation":"move","from":"/structured_payload/findings/0/match","path":"/structured_payload/findings/1/context/0/match"},{"operation":"move","from":"/structured_payload/findings/1/match","path":"/structured_payload/findings/0/context/0/match"}]}`
	if _, err := w.continueRepair(target); err == nil {
		t.Fatal("crossed moves into numbered locations passed validation")
	}
	after := w.c.todoItemByID(target)
	if len(w.requests) != 1 || after.Status != TaskBlocked || after.ResultCandidate == nil || after.ResultCandidate.Prepared || after.ExecutionReceipt.RepairProvenance.Success {
		t.Fatalf("invalid move accepted or wrong turn count: %s, %d calls", after.Status, len(w.requests))
	}
	for i := range 2 {
		if pointer := fmt.Sprintf("/structured_payload/findings/%d/context/0", i); !strings.Contains(after.ExecutionReceipt.RepairProvenance.Error, pointer) {
			t.Errorf("rejection omitted %s: %s", pointer, after.ExecutionReceipt.RepairProvenance.Error)
		}
	}
	if !strings.Contains(after.ExecutionReceipt.RepairProvenance.Error, "one_of_overlap") {
		t.Errorf("moves were blocked for another reason: %s", after.ExecutionReceipt.RepairProvenance.Error)
	}
	w.restart(t)
	replayed := w.c.todoItemByID(target)
	// A rejected worker edit may leave its own unprepared revision. The
	// original submission remains immutable and neither can feed discovery.
	original := stopped.ResultCandidate
	current := replayed.ResultCandidate
	if current == nil || current.Prepared || (current.SHA256 != original.SHA256 && current.ParentSHA256 != original.SHA256) {
		t.Fatalf("lost original rejection: %+v", current)
	}
	doc := candidateArguments(t, w.c, original)
	if !sameCanonicalEvidence(doc["structured_payload"], want) {
		t.Fatalf("original claims, evidence or match ownership changed: got %v, want %v", doc["structured_payload"], want)
	}
	if !sameCanonicalEvidence(after.ExecutionReceipt, replayed.ExecutionReceipt) || stopped.ExecutionReceipt.TranscriptRef != replayed.ExecutionReceipt.TranscriptRef {
		t.Fatal("replay changed the rejection or read evidence")
	}
	if err := w.dispatch("prepare-discovery"); err == nil || w.item("prepare-discovery") != nil {
		t.Fatal("rejected lookups entered discovery")
	}
	preview, err = w.previewRepair(t, target, w.c.maxConcurrent, nil)
	if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 || !maps.Equal(w.acceptedParts(t), parts) || w.parts.Load() != 6 || githubCalls(t, w.logPath) != calls {
		t.Fatalf("repeated work or reopened repair: %+v %v", preview, err)
	}
}

func TestHufuPRReviewerMatchHandoff(t *testing.T) {
	findings := []map[string]any{
		{"path": "source.go", "side": "new", "line": 1, "summary": "Empty quote may match", "severity": "warning", "detail": "An empty quote can match any line.",
			"context": []map[string]any{{"path": "old guard.go", "side": "old", "match": "if quote"}}},
		{"path": "old guard.go", "side": "old", "summary": "Low-impact follow-up", "severity": "info", "detail": "The removed guard changes the fallback.",
			"context": []map[string]any{{"path": "source.go", "side": "new", "line": 1}}},
	}
	s := startStatusReview(t, "", []map[string]any{}, findings, "")
	t.Setenv("PR_LOOKUP_CHANGED_FILES", "3")
	t.Setenv("PR_LOOKUP_FILE_PAGES", "")
	s.payload["context_status"] = "insufficient"
	s.payload["requests"] = []map[string]any{{"path": "source.go", "side": "new", "match": "preserve()"}}
	s.dispatchUntilIntegration(t)
	s.assertPayloadKept(t, s.item("analyze-pr").TypedResult)
	s.integrate = func(_ *TodoItem, read string) (map[string]any, string, error) {
		if !strings.Contains(read, `"match":"preserve()"`) || !strings.Contains(read, "subprocess()") {
			t.Error("discovery lost the separate lookup or its source")
		}
		return map[string]any{"report": "Checked the caller.", "requests": []any{}, "findings": []any{}, "limitations": []any{}}, TaskResultStatusSuccess, nil
	}
	s.c.workerAgentOverride = s.worker()
	if err := s.dispatch("integrate-pr"); err != nil {
		t.Fatal(err)
	}
	s.finish(t)
	if s.submissions != 1 || s.repairs != 0 || s.parts.Load() != 1 {
		t.Fatalf("submissions=%d repairs=%d reads=%d", s.submissions, s.repairs, s.parts.Load())
	}
	// The verification fixture checks the source at the anchor and the
	// supporting excerpt. Also check ownership in the actual verifier input.
	wants := make(map[string]map[string]any)
	for i, finding := range findings {
		id := fmt.Sprintf("%s/%d", s.item("analyze-pr").ID, i)
		wants[id] = maps.Clone(finding)
		// The verifier gets source excerpts in place of the reviewer's
		// part ID, which we checked on the accepted payload above.
		delete(wants[id], "evidence")
	}
	for _, task := range s.c.taskTracker.TodoList().Items() {
		if task.ContractID != "verify-findings" {
			continue
		}
		for _, ref := range task.WorksetBinding.Inputs {
			raw, err := readWholeArtifact(t, s.c, s.ctx, ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			var data struct {
				Candidate struct {
					ID      string
					Finding map[string]any
				}
				Excerpts []struct{ Location map[string]any }
			}
			if err := json.Unmarshal([]byte(raw), &data); err != nil {
				t.Fatal(err)
			}
			id := data.Candidate.ID
			expected := wants[id]
			if expected == nil || !sameCanonicalEvidence(data.Candidate.Finding, expected) {
				t.Fatalf("unexpected finding %s: %+v", id, data.Candidate)
			}
			loc := expected["context"].([]map[string]any)[0]
			if len(data.Excerpts) != 2 || !sameCanonicalEvidence(data.Excerpts[1].Location, loc) {
				t.Errorf("context for finding %s changed: %+v", id, data.Excerpts)
			}
			delete(wants, id)
		}
	}
	if len(wants) != 0 {
		t.Fatalf("missing findings: %v", wants)
	}
}
