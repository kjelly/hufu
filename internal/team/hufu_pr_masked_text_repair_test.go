package team

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
)

const (
	prMaskedSecret  = "integratorLeak330"
	prMaskedReport  = "/structured_payload/report"
	prMaskedImpact  = "/structured_payload/limitations/0/impact"
	prRestatedNote  = "The usage comparison in admitStep is masked, so whether a step without usage passes is unconfirmed."
	prMaskedMessage = "[REDACTED] marks what it removed"
)

// startMaskedTextStop runs a review whose integration quotes a masked value in
// its report and its limitation, as in the review that issue #330 reports. It
// returns the stopped integration.
func startMaskedTextStop(t *testing.T) (*maskedEvidenceReview, *TodoItem) {
	t.Helper()
	r := startMaskedEvidenceReview(t, true)
	r.alterIntegration = func(payload map[string]any) {
		payload["report"] = "Compared api_token=" + prMaskedSecret + " first. " + r.report
		payload["limitations"] = []map[string]string{{"kind": "patch_redaction", "impact": "Read api_token=" + prMaskedSecret + " first. " + r.impact}}
	}
	raw, err := json.Marshal(map[string]any{"edits": []map[string]any{replaceEdit(prMaskedReport, prRestatedNote), replaceEdit(prMaskedImpact, prRestatedNote)}})
	if err != nil {
		t.Fatal(err)
	}
	r.edits, r.repairPrompt, r.revision = string(raw), prMaskedMessage, prRestatedNote
	r.dispatchUntilIntegration(t)
	if err := r.dispatch("integrate-pr"); err == nil {
		t.Fatal("a masked submission completed the integration")
	}
	stopped := r.item("integrate-pr")
	proof := stopped.ExecutionReceipt.RepairProvenance
	if stopped.Status != TaskBlocked || proof.Attempted || proof.FailureReason != RepairFailureSource || !strings.Contains(proof.Error, "attribution="+redactionModelField) ||
		r.counts() != [4]int32{2, 1, 0, 0} {
		t.Fatalf("stop = %s %+v counts=%v, want source_invalid without a repair", stopped.Status, proof, r.counts())
	}
	r.alterIntegration = nil
	return r, stopped
}

// assertNoMaskedSecret searches every provider request and every stored file.
func (r *condenseWorkflow) assertNoMaskedSecret(t *testing.T) {
	t.Helper()
	if strings.Contains(strings.Join(r.requests, "\n"), prMaskedSecret) {
		t.Fatal("a model request holds the masked value")
	}
	if err := filepath.WalkDir(r.c.session.Workspace, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		content, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(content), prMaskedSecret) {
			t.Errorf("%s holds the masked value", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// The operator's repair restates only the two masked texts. The parts, the
// work receipt and the other fields stay, and the review still passes its
// follow-up, independent verification and final acceptance.
func TestHufuPRMaskedTextRepairKeepsCompletedWork(t *testing.T) {
	r, stopped := startMaskedTextStop(t)
	parts, receipt, calls := r.acceptedParts(t), stopped.ExecutionReceipt, githubCalls(t, r.logPath)
	r.restart(t)
	if resumed, _ := r.c.ResumeInterruptedTasks(r.ctx); resumed != 0 {
		t.Fatalf("ordinary resume ran %d tasks", resumed)
	}
	preview, err := r.previewRepair(t, stopped.ID, r.c.maxConcurrent, nil)
	if err != nil || preview.Disposition != RecoveryRepairSubmission || preview.OriginalReason != RepairFailureSource || preview.TurnsUsed != 0 || preview.AdditionalTurns != 1 ||
		preview.AcceptedTasks == nil || *preview.AcceptedTasks < len(parts) || !preview.ContinuesWorkflow || len(preview.Checks) != 1 || !strings.Contains(preview.Checks[0].Diagnostic, "locations=/") {
		t.Fatalf("preview = %+v (%v)", preview, err)
	}
	if fields := slices.Sorted(slices.Values(preview.RestatableFields)); !slices.Equal(fields, []string{prMaskedImpact, prMaskedReport}) {
		t.Fatalf("restatable fields = %v", fields)
	}
	if r.counts() != [4]int32{2, 1, 0, 0} || githubCalls(t, r.logPath) != calls || r.item("integrate-pr").Status != TaskBlocked {
		t.Fatalf("reopening or previewing started work: %v", r.counts())
	}

	if resumed, err := r.continueRepair(stopped.ID); err != nil || resumed != 1 {
		t.Fatalf("repair ran %d tasks: %v (%s)", resumed, err, r.item("integrate-pr").Detail)
	}
	repaired := r.item("integrate-pr")
	if repaired.Status != TaskDone || !isVerifySuccess(repaired.VerifyResult) || r.counts() != [4]int32{2, 1, 1, 1} || githubCalls(t, r.logPath) != calls {
		t.Fatalf("repaired integration = %s (%s), counts = %v", repaired.Status, repaired.Detail, r.counts())
	}
	if repaired.ExecutionReceipt.RunID != receipt.RunID || repaired.ExecutionReceipt.TranscriptRef != receipt.TranscriptRef ||
		repaired.ExecutionReceipt.WorkSubmissionRejection != receipt.WorkSubmissionRejection || receipt.WorkSubmissionRejection.ReceiptID == "" || !maps.Equal(r.acceptedParts(t), parts) {
		t.Fatal("repair changed the work receipt, its rejection or an accepted part")
	}
	before, after := candidateArguments(t, r.c, stopped.ResultCandidate), candidateArguments(t, r.c, repaired.ResultCandidate)
	for _, path := range []string{prMaskedReport, prMaskedImpact} {
		masked, err := resolveJSONPointer(before, path)
		if err != nil || !strings.Contains(fmt.Sprint(masked), "[REDACTED]") || replaceJSONPointer(after, fixedCollectionPointerTokens(path), masked) != nil {
			t.Fatalf("%s = %v (%v)", path, masked, err)
		}
	}
	if repaired.ResultCandidate.ParentSHA256 != stopped.ResultCandidate.SHA256 || !reflect.DeepEqual(before, after) {
		t.Fatal("repair changed another field or lost the rejected submission")
	}

	r.dispatchAll(t, "prepare-followup", "integrate-followup")
	r.finishAfter(t, "collect-finding-context", "verify-findings")
	if r.counts() != [4]int32{2, 2, 1, 1} || !maps.Equal(r.acceptedParts(t), parts) {
		t.Fatalf("acceptance repeated completed work: %v", r.counts())
	}
	assertPRPublicationCalls(t, r.logPath, false)
	history := repaired.ExecutionReceipt.RepairProvenance

	// Replay keeps the grant and the revision, and the journal still holds the
	// original refusal as it was written.
	r.restart(t)
	replayed := r.item("integrate-pr")
	if !sameCanonicalEvidence(replayed.ExecutionReceipt.RepairProvenance, history) || len(history.OperatorGrants) != 1 || len(history.History) != 1 || !history.History[0].Success {
		t.Fatalf("replayed repair history = %+v", replayed.ExecutionReceipt.RepairProvenance)
	}
	events, err := r.c.EventStore().ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	grant := slices.IndexFunc(events, func(event RunEvent) bool {
		return event.TaskID == stopped.ID && strings.Contains(string(event.Payload), `"result_repair_grant"`)
	})
	if grant < 0 {
		t.Fatal("the grant was not recorded")
	}
	original := todoItemByID(ReduceToSessionData(events[:grant]).Tasks, stopped.ID)
	if original.Status != TaskBlocked || !sameCanonicalEvidence(original.ExecutionReceipt, receipt) {
		t.Fatal("the original refusal was rewritten")
	}
	if _, err := r.continueRepair(stopped.ID); err == nil || r.counts() != [4]int32{2, 2, 1, 1} {
		t.Fatalf("a finished integration was repaired again: %v", err)
	}
	r.assertNoMaskedSecret(t)
}

// Without authentic evidence the preview names the failed check, and no model,
// tool or GitHub call starts.
func TestHufuPRMaskedTextRepairNeedsAuthenticEvidence(t *testing.T) {
	r, stopped := startMaskedTextStop(t)
	r.restart(t)
	calls := githubCalls(t, r.logPath)
	task := func(source *ResumeSource) *TodoItem { return todoItemByID(source.Session.Tasks, stopped.ID) }
	for _, tc := range []struct {
		name, check string
		concurrency int
		change      func(*ResumeSource)
	}{
		{name: "execution authorization changed", check: "policy", concurrency: r.c.maxConcurrent + 1},
		{name: "forged rejection receipt", check: "sources", change: func(source *ResumeSource) {
			task(source).ExecutionReceipt.RepairProvenance.SubmissionReceiptID = "receipt-0000000000000000"
			task(source).FailureEvent.ReceiptID = "receipt-0000000000000000"
		}},
		{name: "receipt of another transcript", check: "sources", change: func(source *ResumeSource) {
			task(source).ExecutionReceipt.TranscriptRef = todoItemByID(source.Session.Tasks, "2").ExecutionReceipt.TranscriptRef
		}},
		{name: "input snapshot changed", check: "sources", change: func(source *ResumeSource) {
			source.Session.RunInputSnapshots[0].SnapshotHash = "sha256:" + strings.Repeat("0", 64)
		}},
		{name: "preserved submission replaced", check: "sources", change: func(source *ResumeSource) {
			task(source).ResultCandidate.SHA256 = strings.Repeat("0", 64)
		}},
		{name: "preserved submission missing", check: "sources", change: func(source *ResumeSource) { task(source).ResultCandidate = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview, err := r.previewRepair(t, stopped.ID, max(tc.concurrency, r.c.maxConcurrent), tc.change)
			if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 || preview.ContinuesWorkflow || len(preview.RestatableFields) != 0 ||
				len(preview.Checks) != 1 || preview.Checks[0].Code != tc.check || preview.Checks[0].Passed || preview.Checks[0].Diagnostic == "" {
				t.Fatalf("preview = %+v (%v), want a refusal by the %s check", preview, err, tc.check)
			}
		})
	}
	if resumed, err := r.c.ResumeInterruptedTasks(WithResultRepairModel(WithResultOnlyRepair(r.ctx, stopped.ID), "ollama/secondary")); err == nil || resumed != 0 ||
		!strings.Contains(err.Error(), "must retain its original target") {
		t.Fatalf("repair model selection: resumed=%d err=%v", resumed, err)
	}
	if r.counts() != [4]int32{2, 1, 0, 0} || githubCalls(t, r.logPath) != calls {
		t.Fatalf("a refusal started work: %v", r.counts())
	}
	r.assertNoMaskedSecret(t)
}

// A refused revision and a cancelled turn both spend the granted correction.
// Reopening does not return it, and nothing completed is repeated.
func TestHufuPRMaskedTextRepairBudgetIsNotReset(t *testing.T) {
	copied, err := json.Marshal(map[string]any{"edits": []map[string]any{replaceEdit(prMaskedReport, "Compared api_token=[REDACTED] only."), replaceEdit(prMaskedImpact, prRestatedNote)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		edits     string
		verdict   string
		cancelled bool
		reviews   int32
	}{
		{name: "revision rejected again", edits: string(copied)},
		{name: "meaning changed", verdict: reviewerChanged, reviews: 1},
		{name: "cancelled before an answer", cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, stopped := startMaskedTextStop(t)
			parts := r.acceptedParts(t)
			r.restart(t)
			if tc.edits != "" {
				r.edits = tc.edits
			}
			if tc.verdict != "" {
				r.verdict = tc.verdict
			}
			repairs := int32(1)
			if tc.cancelled {
				repairs = 0
				cancelMaskedRepair(t, r.condenseWorkflow, stopped.ID)
			} else if _, err := r.continueRepair(stopped.ID); err == nil {
				t.Fatal("the stopped repair completed the integration")
			}
			r.restart(t)
			if resumed, _ := r.c.ResumeInterruptedTasks(r.ctx); resumed != 0 {
				t.Fatalf("ordinary resume ran %d tasks", resumed)
			}
			spent := r.item("integrate-pr")
			proof := spent.ExecutionReceipt.RepairProvenance
			if spent.Status == TaskDone || spent.ResultCandidate.SHA256 != stopped.ResultCandidate.SHA256 || proof.RepairAttempts != 1 || len(proof.OperatorGrants) != 1 ||
				r.counts() != [4]int32{2, 1, repairs, tc.reviews} || !maps.Equal(r.acceptedParts(t), parts) {
				t.Fatalf("after the stop: %s %+v counts=%v", spent.Status, proof, r.counts())
			}
			r.assertNoDownstream(t)
			preview, err := r.previewRepair(t, stopped.ID, r.c.maxConcurrent, nil)
			if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 {
				t.Fatalf("preview = %+v (%v)", preview, err)
			}
			if resumed, err := r.continueRepair(stopped.ID); err == nil || resumed != 0 || r.counts() != [4]int32{2, 1, repairs, tc.reviews} {
				t.Fatalf("a spent repair ran again: resumed=%d err=%v counts=%v", resumed, err, r.counts())
			}
			r.assertNoMaskedSecret(t)
		})
	}
}

func cancelMaskedRepair(t *testing.T, r *condenseWorkflow, id string) {
	t.Helper()
	run := r.ctx
	cancelled, cancel := context.WithCancel(run)
	t.Cleanup(cancel)
	r.c.repairAgentOverride = scriptWorker(scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		cancel()
		return nil, context.Canceled
	}})
	if err := r.c.startProviderExecutionBoundary(run); err != nil {
		t.Fatal(err)
	}
	r.ctx = withTestProtocolRepairInvocationContext(cancelled)
	if _, err := r.continueRepair(id); err == nil {
		t.Fatal("cancelled repair succeeded")
	}
	r.ctx = run
}

func checkReviewerEvidenceRefusals(t *testing.T, w *condenseWorkflow, id string) {
	t.Helper()
	for name, change := range map[string]func(*ExecutionReceipt){
		"missing dispatch": func(r *ExecutionReceipt) { r.ResultWorkDispatchID = "" },
		"wrong producer":   func(r *ExecutionReceipt) { r.ProducerID = "another" },
		"wrong attempt":    func(r *ExecutionReceipt) { r.Attempt++ },
		"other run":        func(r *ExecutionReceipt) { r.RunID = "another" },
		"missing scope":    func(r *ExecutionReceipt) { r.ArtifactScope = nil },
	} {
		t.Run(name, func(t *testing.T) {
			preview, err := w.previewRepair(t, id, w.c.maxConcurrent, func(source *ResumeSource) { change(todoItemByID(source.Session.Tasks, id).ExecutionReceipt) })
			if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 || len(preview.RestatableFields) != 0 || len(preview.Checks) != 1 || preview.Checks[0].Passed || preview.Checks[0].Diagnostic == "" {
				t.Fatalf("invalid evidence preview=%+v err=%v", preview, err)
			}
		})
	}
}

func TestHufuPRMaskedReviewerRepairKeepsAcceptedPart(t *testing.T) {
	const detail = "/structured_payload/findings/0/detail"
	for _, tc := range []struct {
		name            string
		fields          []string
		citeKey, cancel bool
	}{
		{"one detail", []string{detail}, false, false},
		{"two details only with read key", []string{detail, "/structured_payload/findings/1/detail"}, true, false},
		{"cancel two details with read key", []string{detail, "/structured_payload/findings/1/detail"}, true, true},
		{"two details and report", []string{detail, "/structured_payload/findings/1/detail", prMaskedReport}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startCondenseWorkflow(t)
			w.citeReadKey = tc.citeKey
			const quote = " api_token=" + prMaskedSecret
			w.analyze = func(item *TodoItem, payload map[string]any) string {
				if item.ExecutionTarget.String() == "ollama/secondary" {
					findings := payload["findings"].([]map[string]any)
					findings[0]["detail"] = "Empty quote may match." + quote
					if len(tc.fields) > 1 {
						findings[1]["detail"] = "Every subprocess hangs." + quote
						if !slices.Contains(tc.fields, prMaskedReport) {
							return "success"
						}
						payload["report"] = "Secondary review." + quote
					}
					payload["limitations"] = []map[string]string{{"kind": "missing_context", "impact": "Caller not checked."}}
					return "completed_with_gaps"
				}
				return "success"
			}
			if err := w.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			if err := w.dispatch("analyze-pr"); err == nil {
				t.Fatal("masked review accepted")
			}
			parts := w.acceptedParts(t)
			stopped := w.c.todoItemByID("3")
			if len(parts) != 1 || stopped == nil || stopped.Status != TaskBlocked || stopped.ExecutionReceipt == nil || w.counts() != [4]int32{2, 0, 0, 0} {
				t.Fatalf("parts=%v calls=%v stopped=%+v", parts, w.counts(), stopped)
			}
			receipt := stopped.ExecutionReceipt
			if receipt.WorkSubmissionFailure != RepairFailureSource || receipt.RepairProvenance == nil || !strings.Contains(receipt.RepairProvenance.Error, "attribution=model_field") || receipt.WorkSubmissionRejection.ReceiptID == "" {
				t.Fatalf("unexpected refusal: %+v", receipt.RepairProvenance)
			}
			calls := githubCalls(t, w.logPath)
			w.restart(t)
			if tc.citeKey && !tc.cancel {
				checkReviewerEvidenceRefusals(t, w, stopped.ID)
			}
			preview, err := w.previewRepair(t, stopped.ID, w.c.maxConcurrent, nil)
			if err != nil || preview.Disposition != RecoveryRepairSubmission || preview.SourceRunID != receipt.RunID || preview.BranchID != stopped.ResultCandidate.BranchID || preview.TurnsUsed != 0 || preview.AdditionalTurns != 1 || !slices.Equal(slices.Sorted(slices.Values(preview.RestatableFields)), tc.fields) {
				t.Fatalf("preview=%+v err=%v", preview, err)
			}
			if tc.cancel {
				cancelMaskedRepair(t, w, stopped.ID)
				w.restart(t)
				if resumed, _ := w.c.ResumeInterruptedTasks(w.ctx); resumed != 0 {
					t.Fatal("ordinary resume repeated review")
				}
				spent := w.c.todoItemByID(stopped.ID)
				proof := spent.ExecutionReceipt.RepairProvenance
				if proof.RepairAttempts != 1 || len(proof.OperatorGrants) != 1 || spent.ResultCandidate.SHA256 != stopped.ResultCandidate.SHA256 {
					t.Fatal("cancelled repair lost its grant or candidate")
				}
				if n, err := w.continueRepair(stopped.ID); err == nil || n != 0 || !maps.Equal(w.acceptedParts(t), parts) || githubCalls(t, w.logPath) != calls || w.counts() != [4]int32{2, 0, 0, 0} {
					t.Fatal("cancelled repair allowed another turn or repeated work")
				}
				w.assertNoMaskedSecret(t)
				return
			}
			revisions := []string{"An empty quote could match.", "All subprocesses hang.", "Review by the secondary model."}
			var edits []any
			for i, path := range tc.fields {
				edits = append(edits, replaceEdit(path, revisions[i]))
			}
			raw, err := json.Marshal(map[string]any{"edits": edits})
			if err != nil {
				t.Fatal(err)
			}
			w.edits, w.repairPrompt, w.revision = string(raw), prMaskedMessage, revisions[0]
			if n, err := w.continueRepair(stopped.ID); err != nil || n != 1 {
				t.Fatalf("repair=%d err=%v reason=%s", n, err, w.c.todoItemByID(stopped.ID).ExecutionReceipt.RepairProvenance.Error)
			}
			repaired := w.c.todoItemByID(stopped.ID)
			var request struct {
				Model string `json:"model"`
			}
			if len(w.requests) != 2 || json.Unmarshal([]byte(w.requests[0]), &request) != nil || request.Model != "secondary" {
				t.Fatal("repair did not use the original reviewer model")
			}
			before := candidateArguments(t, w.c, stopped.ResultCandidate)
			after := candidateArguments(t, w.c, repaired.ResultCandidate)
			for i, path := range tc.fields {
				if err := replaceJSONPointer(before, fixedCollectionPointerTokens(path), revisions[i]); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(before, after) || repaired.ResultCandidate.ParentSHA256 != stopped.ResultCandidate.SHA256 || repaired.ExecutionTarget.String() != stopped.ExecutionTarget.String() {
				t.Fatal("repair changed unrelated fields, reviewer or candidate history")
			}
			w.restart(t)
			replayed := w.c.todoItemByID(stopped.ID)
			got := w.acceptedParts(t)
			if replayed.ExecutionReceipt.WorkSubmissionRejection != receipt.WorkSubmissionRejection ||
				replayed.ExecutionReceipt.TranscriptRef != receipt.TranscriptRef || !sameCanonicalEvidence(repaired.ExecutionReceipt, replayed.ExecutionReceipt) {
				t.Fatal("replay changed the rejection, transcript or repair receipt")
			}
			if len(got) != 2 || w.counts() != [4]int32{2, 0, 1, 1} || githubCalls(t, w.logPath) != calls {
				t.Fatalf("replay parts=%v calls=%v", got, w.counts())
			}
			for id, hash := range parts {
				if got[id] != hash {
					t.Fatal("accepted part changed")
				}
			}
			w.assertNoMaskedSecret(t)
			if err := w.dispatch("prepare-discovery"); err != nil {
				t.Fatal(err)
			}
			assertPRPublicationCalls(t, w.logPath, false)
		})
	}
}

// An exact locator loses its identity when masked. Unlike report prose, it
// cannot be safely restated from the persisted candidate.
func TestHufuPRMaskedReviewerMatchStops(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second string
		index         int
	}{
		{"first", "api_token=" + prMaskedSecret, "return", 0},
		{"second", "subprocess()", "api_token=" + prMaskedSecret, 1},
		{"both", "api_token=" + prMaskedSecret, "api_token=" + prMaskedSecret, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkMaskedReviewerMatch(t, tc.first, tc.second, tc.index)
		})
	}
}

func checkMaskedReviewerMatch(t *testing.T, first, second string, index int) {
	t.Helper()
	w := startCondenseWorkflow(t)
	w.analyze = func(item *TodoItem, payload map[string]any) string {
		if item.ExecutionTarget.String() == "ollama/secondary" {
			payload["context_status"] = "insufficient"
			payload["requests"] = []map[string]any{
				{"path": "source.go", "side": "new", "match": first},
				{"path": "old guard.go", "side": "old", "match": second},
			}
			payload["limitations"] = []map[string]string{{"kind": "missing_context", "impact": reviewerGapImpact}}
			return "completed_with_gaps"
		}
		return "success"
	}
	if err := w.dispatch("fetch-pr"); err != nil {
		t.Fatal(err)
	}
	if err := w.dispatch("analyze-pr"); err == nil {
		t.Fatal("accepted a masked lookup")
	} else if strings.Contains(err.Error(), prMaskedSecret) {
		t.Fatal("first refusal exposed the masked lookup")
	}
	stopped := w.c.todoItemByID("3")
	parts, calls := w.acceptedParts(t), githubCalls(t, w.logPath)
	if len(parts) != 1 || stopped == nil || stopped.Status != TaskBlocked || stopped.ExecutionReceipt == nil {
		t.Fatal("expected one accepted review and one blocked review")
	}
	receipt := stopped.ExecutionReceipt
	proof := receipt.RepairProvenance
	if receipt.WorkSubmissionFailure != RepairFailureSource || receipt.WorkSubmissionRejection.ReceiptID == "" || proof == nil || proof.Attempted || !strings.Contains(proof.Error, "attribution=model_field") || !strings.Contains(proof.Error, fmt.Sprintf("/requests/%d/match", index)) {
		t.Fatal("missing model-field refusal for the unsafe match")
	}
	w.assertNoMaskedSecret(t)
	w.restart(t)
	cancelled, cancel := context.WithCancel(w.ctx)
	cancel()
	if resumed, _ := w.c.ResumeInterruptedTasks(cancelled); resumed != 0 {
		t.Fatal("cancelled resume restarted a review")
	}
	w.restart(t)
	if resumed, _ := w.c.ResumeInterruptedTasks(w.ctx); resumed != 0 {
		t.Fatal("ordinary resume restarted a refused review")
	}
	preview, err := w.previewRepair(t, stopped.ID, w.c.maxConcurrent, nil)
	if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 || len(preview.RestatableFields) != 0 || strings.Contains(fmt.Sprintf("%+v", preview), prMaskedSecret) {
		t.Fatal("unsafe repair preview")
	}
	replayed := w.c.todoItemByID(stopped.ID)
	if replayed.Status != TaskBlocked || replayed.ExecutionReceipt.WorkSubmissionRejection != receipt.WorkSubmissionRejection || !maps.Equal(w.acceptedParts(t), parts) || githubCalls(t, w.logPath) != calls || w.counts() != [4]int32{2, 0, 0, 0} {
		t.Fatal("replay changed the refusal or repeated completed work")
	}
	w.assertNoMaskedSecret(t)
}

func TestHufuPRMaskedReportAutomaticRepair(t *testing.T) {
	for _, tc := range []struct {
		name     string
		revision string
		verdict  string
		cancel   bool
		counts   [4]int32
	}{
		{"equivalent", prRestatedNote, reviewerEquivalent, false, [4]int32{2, 1, 1, 1}},
		{"changed meaning", prRestatedNote, reviewerChanged, false, [4]int32{2, 1, 1, 1}},
		{"repeated masking", "Compared api_token=[REDACTED] first.", reviewerEquivalent, false, [4]int32{2, 1, 1, 0}},
		{"cancelled", prRestatedNote, reviewerEquivalent, true, [4]int32{2, 1, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startMaskedEvidenceReview(t, true)
			r.dispatchUntilIntegration(t)
			parts := r.acceptedParts(t)
			r.alterIntegration = func(payload map[string]any) {
				payload["report"] = "Compared api_token=" + prMaskedSecret + " first. " + r.report
			}
			raw, err := json.Marshal(map[string]any{"edits": []map[string]any{replaceEdit(prMaskedReport, tc.revision)}})
			if err != nil {
				t.Fatal(err)
			}
			r.edits, r.repairPrompt, r.revision, r.verdict = string(raw), prMaskedMessage, tc.revision, tc.verdict
			wantDone := tc.name == "equivalent"
			if tc.cancel {
				r.cancelRepair(t, "integrate-pr")
			} else if err := r.dispatch("integrate-pr"); (err == nil) != wantDone {
				t.Fatalf("integration error = %v, counts = %v", err, r.counts())
			}
			r.alterIntegration = nil
			item := r.item("integrate-pr")
			receipt := item.ExecutionReceipt
			p := receipt.RepairProvenance
			if receipt.WorkSubmissionFailure != RepairFailureSource || receipt.WorkSubmissionRejection.ReceiptID == "" ||
				!strings.Contains(receipt.WorkSubmissionRejection.Stderr, "attribution=model_field") ||
				p == nil || p.Success != wantDone || p.RepairAttempts != 1 || len(p.History) != 1 || len(p.OperatorGrants) != 0 ||
				r.counts() != tc.counts || !maps.Equal(parts, r.acceptedParts(t)) {
				t.Fatalf("status=%s failure=%s counts=%v", item.Status, receipt.WorkSubmissionFailure, r.counts())
			}
			r.assertNoMaskedSecret(t)
			if wantDone {
				if item.Status != TaskDone || !isVerifySuccess(item.VerifyResult) || item.ResultCandidate == nil || item.ResultCandidate.ParentSHA256 == "" {
					t.Fatal("missing verified revision")
				}
				before := candidateArguments(t, r.c, &ResultCandidate{ArtifactID: "sha256-" + item.ResultCandidate.ParentSHA256})
				after := candidateArguments(t, r.c, item.ResultCandidate)
				if err := replaceJSONPointer(before, fixedCollectionPointerTokens(prMaskedReport), tc.revision); err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("the revision changed more than the rejected report")
				}
				r.dispatchAll(t, "prepare-followup", "integrate-followup")
				r.finishAfter(t, "collect-finding-context", "verify-findings")
				assertPRPublicationCalls(t, r.logPath, false)
			} else {
				r.assertNoDownstream(t)
			}
			counts := r.counts()
			r.restart(t)
			if resumed, _ := r.c.ResumeInterruptedTasks(r.ctx); resumed != 0 || r.counts() != counts || !maps.Equal(parts, r.acceptedParts(t)) ||
				!sameCanonicalEvidence(receipt, r.item("integrate-pr").ExecutionReceipt) {
				t.Fatal("restart repeated work or changed receipt")
			}
			replayed := r.item("integrate-pr")
			if tc.cancel && (replayed.Status != TaskError || replayed.FailureEvent == nil ||
				replayed.FailureEvent.FailureClass != FailureCancelled || len(replayed.FailureFingerprints) != 0) {
				t.Fatalf("cancelled integration = %s (%+v)", replayed.Status, replayed.FailureEvent)
			}
			if !wantDone && (receipt.ExitCode == nil || *receipt.ExitCode == 0) {
				t.Fatal("failed correction recorded a successful attempt")
			}
			if !wantDone {
				preview, err := r.previewRepair(t, item.ID, r.c.maxConcurrent, nil)
				if err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 {
					t.Fatalf("preview=%+v err=%v", preview, err)
				}
			}
			r.assertNoMaskedSecret(t)
		})
	}
}

func TestHufuPRMaskedReportControls(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		maskSource, maskReport bool
	}{
		{"valid report", false, false},
		{"source only", true, false},
		{"source and report", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startMaskedEvidenceReview(t, true)
			r.dispatchUntilIntegration(t)
			parts := r.acceptedParts(t)
			r.alterIntegration = func(payload map[string]any) {
				if tc.maskSource {
					payload["requests"].([]map[string]any)[0]["match"] = "api_token=" + prMaskedSecret
				}
				if tc.maskReport {
					payload["report"] = "Compared api_token=" + prMaskedSecret + " first. " + r.report
				}
			}
			err := r.dispatch("integrate-pr")
			item := r.item("integrate-pr")
			if (err != nil) != tc.maskSource || item.ResultCandidate != nil || r.counts() != [4]int32{2, 1, 0, 0} || !maps.Equal(parts, r.acceptedParts(t)) {
				t.Fatalf("integration status=%s counts=%v", item.Status, r.counts())
			}
			if tc.maskSource {
				preview, err := r.previewRepair(t, item.ID, r.c.maxConcurrent, nil)
				if item.Status != TaskBlocked || item.ExecutionReceipt.WorkSubmissionFailure != RepairFailureSource ||
					err != nil || preview.Disposition != RecoveryBlocked || preview.AdditionalTurns != 0 {
					t.Fatalf("source rejection status=%s preview=%+v err=%v", item.Status, preview, err)
				}
			}
			r.assertNoMaskedSecret(t)
		})
	}
}
