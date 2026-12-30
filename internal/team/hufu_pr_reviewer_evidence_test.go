package team

import (
	"encoding/json"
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
