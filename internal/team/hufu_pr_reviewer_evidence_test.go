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

// A match on a finding has no unique owner. The reviewer must provide
// context with its own path and side before the result can be handed off.
func TestHufuPRReviewerFindingLocators(t *testing.T) {
	for _, misplaced := range []int{2, 1, 0} {
		t.Run(fmt.Sprintf("misplaced=%d", misplaced), func(t *testing.T) {
			findings := []map[string]any{
				{"path": "source.go", "line": 1, "side": "new", "severity": "warning", "summary": "New invocation", "detail": "The added call has no guard."},
				{"path": "source.go", "line": 1, "side": "old", "severity": "info", "summary": "Old implementation", "detail": "The former call was removed."},
			}
			for i, match := range []string{"subprocess()", "old"} {
				if i < misplaced {
					findings[i]["match"] = match
					if misplaced == 1 {
						// The one same-name slot already has an exclusive line locator.
						findings[i]["context"] = []any{map[string]any{"path": "source.go", "side": "new", "line": 1}}
					}
				} else if misplaced == 0 {
					findings[i]["context"] = []any{map[string]any{"path": "source.go", "side": findings[i]["side"], "match": match}}
				}
			}
			s := startStatusReview(t, "", []map[string]any{}, findings, "")
			s.beforeSubmit = func(_ *TodoItem, request reviewerTurn) {
				fields := request.Tools[0].Function.Parameters.Properties["structured_payload"].Properties
				var row, locator struct{ Properties map[string]json.RawMessage }
				var context struct{ Items json.RawMessage }
				if json.Unmarshal(fields["findings"].Items, &row) != nil || row.Properties["match"] != nil ||
					json.Unmarshal(row.Properties["context"], &context) != nil || json.Unmarshal(context.Items, &locator) != nil ||
					locator.Properties["match"] == nil || locator.Properties["side"] == nil || locator.Properties["line"] == nil {
					t.Error("provider schema lost locator placement")
				}
			}
			if err := s.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			calls := githubCalls(t, s.logPath)
			err := s.dispatch("analyze-pr")
			item := s.item("analyze-pr")
			if s.submissions != 1 || s.repairs != 0 || s.parts.Load() != 1 || githubCalls(t, s.logPath) != calls {
				t.Fatal("expected one read, one submission and no repair call")
			}
			if misplaced == 0 {
				if err != nil || item.Status != TaskDone {
					t.Fatalf("valid context blocked: %v", err)
				}
				s.assertPayloadKept(t, item.TypedResult)
				reader := s.c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "integrator", EvidenceFrom: []string{item.ID}}})[0]
				inputs := s.c.dependencyResultsForTask(reader.ID)
				if len(inputs) != 1 || inputs[0].TaskID != item.ID {
					t.Fatal("accepted review missing from dependency view")
				}
				s.assertPayloadKept(t, &inputs[0])
				return
			}
			candidate := item.ResultCandidate
			if result := item.TypedResult; result != nil && (taskResultStatusIsSuccessful(result.Status) || result.StructuredPayload != nil) {
				t.Fatal("rejected locators produced an accepted payload")
			}
			if err == nil || item.Status != TaskBlocked || candidate == nil || candidate.Prepared || len(candidate.Issues) != misplaced {
				t.Fatalf("expected rejected locators: status=%s, err=%v, candidate=%+v", item.Status, err, candidate)
			}
			for i, issue := range candidate.Issues {
				if issue.Code != "additional_property" || issue.Pointer != fmt.Sprintf("/structured_payload/findings/%d/match", i) {
					t.Fatalf("unexpected locator issue: %+v", issue)
				}
			}
			proof := item.ExecutionReceipt.RepairProvenance
			if proof == nil || proof.FailureReason != repairFailurePreparation || !strings.Contains(proof.Error, "candidate_requires_review") {
				t.Fatalf("unexpected repair decision: %+v", proof)
			}
			// Preserve startStatusReview's single-model policy on restore.
			s.restart(t, RunInputAssignment{Name: "pr.review-models", RawValue: []byte(`[]`), Source: RunInputSourceCLI})
			preview, err := s.previewRepair(t, item.ID, s.c.maxConcurrent, nil)
			if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 {
				t.Fatalf("unexpected preview: %+v %v", preview, err)
			}
			replayed := s.c.todoItemByID(item.ID)
			doc, err := s.c.loadResultCandidate(s.ctx, replayed, replayed.ResultCandidate)
			if err != nil || !sameCanonicalEvidence(doc["structured_payload"], s.payload) ||
				!sameCanonicalEvidence(item.ExecutionReceipt, replayed.ExecutionReceipt) || githubCalls(t, s.logPath) != calls || s.parts.Load() != 1 {
				t.Fatalf("replay changed judgments or repeated collection: %v", err)
			}
		})
	}
}

// Neither array order nor a second lookup tells the runtime which source
// a misplaced match describes.
func TestHufuPRReviewerMatchPlacement(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(payload map[string]any, findings []map[string]any)
	}{
		{"reversed", func(_ map[string]any, findings []map[string]any) { slices.Reverse(findings) }},
		{"occupied lookups", func(payload map[string]any, findings []map[string]any) {
			findings[0]["context"] = []map[string]any{{"path": "guard.go", "side": "old", "match": "func check("}}
			payload["context_status"] = "insufficient"
			payload["requests"] = []map[string]any{{"path": "source.go", "side": "new", "match": "func call("}}
		}},
		{"vacant slot on each finding", func(_ map[string]any, findings []map[string]any) {
			for _, finding := range findings {
				finding["context"] = []map[string]any{{"path": "source.go", "side": "new"}}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := []map[string]any{
				{"path": "source.go", "side": "new", "line": 1, "summary": "Unbounded call", "severity": "warning", "detail": "The child can wait forever.", "match": "func run("},
				{"path": "guard.go", "side": "old", "summary": "Guard removed", "severity": "error", "detail": "Empty input now reaches the caller.", "match": "func guard("},
			}
			s := startStatusReview(t, "", []map[string]any{}, findings, "")
			tc.edit(s.payload, findings)
			if err := s.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			err := s.dispatch("analyze-pr")
			item := s.item("analyze-pr")
			if err == nil || item.Status != TaskBlocked || s.parts.Load() != 1 || s.submissions != 1 || s.repairs != 0 {
				t.Fatalf("reads=%d submissions=%d repair calls=%d err=%v", s.parts.Load(), s.submissions, s.repairs, err)
			}
			candidate := item.ResultCandidate
			if candidate == nil || candidate.Prepared || candidate.Version != 1 {
				t.Fatalf("unexpected candidate: %+v", candidate)
			}
			for i := range findings {
				if !containsCandidateIssue(candidate.Issues, ResultSubmissionIssue{Code: "additional_property", Pointer: fmt.Sprintf("/structured_payload/findings/%d/match", i)}) {
					t.Errorf("finding %d match was not rejected: %+v", i, candidate.Issues)
				}
			}
			proof := item.ExecutionReceipt.RepairProvenance
			if proof == nil || proof.FailureReason != repairFailurePreparation || !strings.Contains(proof.Error, "no declared destination with unique ownership") {
				t.Fatalf("expected a preparation stop: %+v", proof)
			}
			doc, err := s.c.loadResultCandidate(s.ctx, item, candidate)
			if err != nil || !sameCanonicalEvidence(doc["structured_payload"], s.payload) {
				t.Fatalf("lost or reassigned rejected data: %v", err)
			}
			if err := s.dispatch("prepare-discovery"); err == nil || s.item("prepare-discovery") != nil {
				t.Error("rejected lookups entered discovery")
			}
		})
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
