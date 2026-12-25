package team

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
)

// These cases extend the offline read-only review regression of issue #296.
// docs/reference/hufu-pr-offline-regression.md maps every acceptance case to
// its test, including the ones that earlier files already cover.

// acceptedParts returns what identifies each accepted reviewer part: the
// payload hash, the receipt that accepted it and the transcript of its work.
func (w *condenseWorkflow) acceptedParts(t *testing.T) map[string]string {
	t.Helper()
	parts := map[string]string{}
	for _, item := range w.c.taskTracker.TodoList().Items() {
		if item.ContractID != "analyze-pr" || item.Status != TaskDone {
			continue
		}
		if !isVerifySuccess(item.VerifyResult) || item.TypedResult == nil || item.TypedResult.StructuredPayload == nil || item.ExecutionReceipt == nil {
			t.Fatalf("part %s is done without a verified result and receipt", item.ID)
		}
		receipt := item.ExecutionReceipt
		parts[item.ID] = strings.Join([]string{item.TypedResult.StructuredPayload.SHA256, receipt.ResultPayloadSHA256, receipt.RunID, receipt.TranscriptRef}, "|")
	}
	return parts
}

// dispatchUntilIntegration runs the review up to the cross-file integration.
func (w *condenseWorkflow) dispatchUntilIntegration(t *testing.T) {
	t.Helper()
	for _, step := range []string{"fetch-pr", "analyze-pr", "prepare-discovery"} {
		if err := w.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
}

// assertNoDownstream checks that nothing after the integration was dispatched,
// and that the runtime refuses to dispatch it now.
func (w *condenseWorkflow) assertNoDownstream(t *testing.T) {
	t.Helper()
	for _, step := range []string{"prepare-followup", "collect-finding-context", "verify-findings", "finish-finding-review", "publish-pr-review", "verify-pr-publication"} {
		if err := w.dispatch(step); err == nil {
			t.Errorf("%s was dispatched after the integration stopped", step)
		}
		if item := w.item(step); item != nil {
			t.Errorf("%s has task %s after the integration stopped", step, item.ID)
		}
	}
}

func githubCalls(t *testing.T, logPath string) string {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A review that stops at the integration is delivered as blocked. Neither the
// canonical outcome nor the stored one reads as a review without defects.
func TestHufuPRBlockedIntegrationIsNotReportedAsDefectFree(t *testing.T) {
	w := startCondenseWorkflow(t)
	w.edits = condenseEdits("Short: " + condensationText(394))
	w.dispatchUntilIntegration(t)
	parts := w.acceptedParts(t)
	if len(parts) != 2 {
		t.Fatalf("accepted parts = %v, want both models", parts)
	}
	if err := w.dispatch("integrate-pr"); err == nil {
		t.Fatal("an overlength revision completed the integration")
	}
	stopped := w.item("integrate-pr")
	w.assertNoDownstream(t)

	// The coordinator cannot close the stopped review as a success.
	plain, err := (&finishTool{coordinator: w.c}).Run(w.ctx, fantasy.ToolCall{Input: `{"response":"No actionable findings confirmed."}`})
	if err != nil || !plain.IsError {
		t.Fatalf("finish accepted a stopped review: %v (%.300s)", err, plain.Content)
	}
	acknowledged, err := (&finishTool{coordinator: w.c}).Run(w.ctx, fantasy.ToolCall{Input: `{"response":"No actionable findings confirmed.","acknowledge_failed_tasks":true}`})
	if err != nil || acknowledged.IsError {
		t.Fatalf("acknowledged finish: %v (%.300s)", err, acknowledged.Content)
	}
	final := w.c.LastRunResult()
	if final == nil || final.Outcome != RunOutcomeBlocked || final.GoalSatisfied || final.ExitCode != 7 || final.CompletedReview {
		t.Fatalf("canonical outcome = %+v, want blocked", final)
	}
	if !slices.ContainsFunc(final.UnresolvedTasks, func(task TaskReference) bool { return task.ID == stopped.ID }) ||
		final.Stats.TasksUnresolved != 1 || final.Acceptance == nil || final.Acceptance.Passed {
		t.Fatalf("outcome lost the unresolved integration: unresolved=%+v stats=%+v", final.UnresolvedTasks, final.Stats)
	}
	// The verified report template never ran, so no heading of it may appear.
	for _, verdict := range []string{"## Actionable findings", "Published review:"} {
		if strings.Contains(final.Response, verdict) {
			t.Errorf("blocked response presents a review verdict %q: %.400s", verdict, final.Response)
		}
	}
	if !strings.Contains(final.Response, condensePath+" has 401 characters, above the limit of 400") {
		t.Errorf("blocked response does not name the rejected field: %.800s", final.Response)
	}
	if w.parts.Load() != 2 || w.work.Load() != 1 || w.repairs.Load() != 1 || w.reviews.Load() != 0 {
		t.Fatalf("parts=%d work=%d repairs=%d reviews=%d, want 2, 1, 1 and 0", w.parts.Load(), w.work.Load(), w.repairs.Load(), w.reviews.Load())
	}

	// The stored outcome and the stored parts match the live ones.
	runID, workspace, calls := final.RunID, w.c.session.Workspace, githubCalls(t, w.logPath)
	if err := w.c.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := ReadResumeSource(workspace, "", runID)
	if err != nil {
		t.Fatal(err)
	}
	saved := source.Session.RunResult
	if saved == nil || saved.RunID != runID || saved.Outcome != RunOutcomeBlocked || saved.GoalSatisfied || saved.Response != final.Response {
		t.Fatalf("stored outcome = %+v, want the canonical blocked result", saved)
	}
	for _, task := range source.Session.Tasks {
		want, isPart := parts[task.ID]
		if !isPart {
			continue
		}
		if task.Status != TaskDone || task.TypedResult == nil || task.TypedResult.StructuredPayload == nil || task.ExecutionReceipt == nil ||
			!strings.HasPrefix(want, task.TypedResult.StructuredPayload.SHA256+"|"+task.ExecutionReceipt.ResultPayloadSHA256+"|") {
			t.Errorf("stored part %s differs from the accepted one", task.ID)
		}
		delete(parts, task.ID)
	}
	if len(parts) != 0 {
		t.Errorf("stored session lost accepted parts: %v", parts)
	}
	assertPRPublicationCalls(t, w.logPath, false)
	if githubCalls(t, w.logPath) != calls {
		t.Error("reading the stored outcome called GitHub")
	}
}

// A cancellation during the repair turn keeps the accepted parts, dispatches
// nothing downstream, and a reopened workspace repeats no completed work.
func TestHufuPRCancelledCounterEvidenceRepairKeepsCompletedParts(t *testing.T) {
	w := startCondenseWorkflow(t)
	w.dispatchUntilIntegration(t)
	parts := w.acceptedParts(t)
	run := w.ctx
	cancelled, cancel := context.WithCancel(run)
	defer cancel()
	repair := scriptWorker(scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		cancel()
		return nil, context.Canceled
	}})
	w.c.repairAgentOverride = repair
	// A scripted repair turn starts no provider access of its own.
	if err := w.c.startProviderExecutionBoundary(run); err != nil {
		t.Fatal(err)
	}
	w.ctx = withTestProtocolRepairInvocationContext(cancelled)
	if err := w.dispatch("integrate-pr"); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("cancelled repair returned %v", err)
	}
	stopped := w.item("integrate-pr")
	if stopped.Status == TaskDone || stopped.TypedResult != nil && stopped.TypedResult.StructuredPayload != nil ||
		stopped.FailureEvent == nil || stopped.FailureEvent.FailureClass != FailureCancelled {
		t.Fatalf("cancelled integration = %s (%+v)", stopped.Status, stopped.FailureEvent)
	}
	// The rejected submission stays whole for a later reviewer.
	if stopped.ResultCandidate == nil || stopped.ResultCandidate.Version != 1 || len(stopped.ResultCandidate.Issues) != 1 ||
		stopped.ResultCandidate.Issues[0].Pointer != condensePath || stopped.ResultCandidate.Issues[0].Code != "max_length" {
		t.Fatalf("cancellation lost the rejected submission: %+v", stopped.ResultCandidate)
	}
	for i, want := range w.entries {
		pointer := fmt.Sprintf("/structured_payload/counter_evidence/%d/summary", i)
		if got, err := resolveJSONPointer(candidateArguments(t, w.c, stopped.ResultCandidate), pointer); err != nil || got != want.Summary {
			t.Fatalf("%s = %v (%v), want the submitted text", pointer, got, err)
		}
	}
	w.assertNoDownstream(t)
	// The run context is still live: the refusal above is the workflow's own.
	w.ctx = run
	w.assertNoDownstream(t)
	if repair.Calls() != 1 || w.parts.Load() != 2 || w.work.Load() != 1 || w.repairs.Load() != 0 || w.reviews.Load() != 0 {
		t.Fatalf("repair turns=%d parts=%d work=%d provider repairs=%d reviews=%d", repair.Calls(), w.parts.Load(), w.work.Load(), w.repairs.Load(), w.reviews.Load())
	}
	receipt, calls := stopped.ExecutionReceipt, githubCalls(t, w.logPath)

	w.restart(t)
	forbidden := scriptWorker(failTurn(fmt.Errorf("model forbidden")))
	w.c.workerAgentOverride, w.c.repairAgentOverride = forbidden, forbidden
	if reopened := w.acceptedParts(t); !maps.Equal(reopened, parts) {
		t.Fatalf("reopened parts = %v, want %v", reopened, parts)
	}
	reopened := w.item("integrate-pr")
	if reopened.Status == TaskDone || reopened.ExecutionReceipt == nil || reopened.ExecutionReceipt.RunID != receipt.RunID ||
		reopened.ExecutionReceipt.TranscriptRef != receipt.TranscriptRef || reopened.ResultCandidate == nil ||
		reopened.ResultCandidate.SHA256 != stopped.ResultCandidate.SHA256 {
		t.Fatalf("reopened integration = %s, receipt %+v", reopened.Status, reopened.ExecutionReceipt)
	}
	// The runtime offers no result-only continuation for a cancelled repair of
	// a workset leaf. It says so instead of resuming or redoing the parts.
	assessment, err := w.c.AssessResultCollectionRecovery(w.ctx, reopened.ID)
	if err != nil || assessment == nil || assessment.Disposition != RecoveryBlocked {
		t.Fatalf("recovery assessment = %+v (%v), want an explicit refusal", assessment, err)
	}
	if resumed, err := w.c.ResumeInterruptedTasks(w.ctx); err != nil || resumed != 0 {
		t.Fatalf("resume ran %d tasks (%v)", resumed, err)
	}
	w.assertNoDownstream(t)
	if forbidden.Calls() != 0 || w.parts.Load() != 2 || w.work.Load() != 1 || w.repairs.Load() != 0 || w.reviews.Load() != 0 {
		t.Fatalf("reopening repeated work: model=%d parts=%d work=%d", forbidden.Calls(), w.parts.Load(), w.work.Load())
	}
	if githubCalls(t, w.logPath) != calls {
		t.Error("reopening the workspace called GitHub")
	}
	assertPRPublicationCalls(t, w.logPath, false)
}

// Issue #276: a reviewer describes source that the runtime masked. The evidence
// already shows the masked statement, so the submission is where a description
// can be rewritten a second time. Naming the file, the function and the
// unchecked behaviour is stored as written. Writing the declaration back with
// its operator is refused at the field, and so is a credential next to it,
// without repeating its value. The stored description is the example that the
// reviewer guidance gives, read from the prompt.
func TestHufuPRReviewerDescribesMaskedGoAssignment(t *testing.T) {
	const (
		secret   = "reviewerLeakSecret276"
		restored = "token := strings.ReplaceAll(part, \"~\", \"~0\") in escapePointer was masked, so the escaping order could not be checked."
		unsafe   = "token := strings.ReplaceAll(token, \"~\", \"~0\") follows api_token=" + secret
	)
	prompt, err := os.ReadFile(filepath.Join("..", "..", ".agent-teams", "hufu-pr", "reviewer.md"))
	if err != nil {
		t.Fatal(err)
	}
	guidance := strings.Join(strings.Fields(string(prompt)), " ")
	_, example, found := strings.Cut(guidance, "For masked code, name the file, the function and the behaviour that could not be checked, for example `")
	description, rule, closed := strings.Cut(example, "`")
	if !found || !closed || description == "" || !strings.HasPrefix(rule, " Never copy the masked line or its `[REDACTED]` marker into any field, and never write the statement back from memory") {
		t.Fatal("reviewer.md lacks the masked code guidance and its example")
	}
	for _, tc := range []struct {
		name, impact string
		rejected     bool
	}{
		{"file, function and unchecked behaviour are stored", description, false},
		{"declaration written back with its operator is rejected at its field", restored, true},
		{"credential beside the assignment is rejected without leaking", unsafe, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startCondenseWorkflow(t)
			w.analyze = func(item *TodoItem, payload map[string]any) string {
				if item.ExecutionTarget.String() != "ollama/secondary" {
					return "success"
				}
				payload["limitations"] = []map[string]string{{"kind": "patch_redaction", "impact": tc.impact}}
				return "completed_with_gaps"
			}
			if err := w.dispatch("fetch-pr"); err != nil {
				t.Fatal(err)
			}
			dispatchErr := w.dispatch("analyze-pr")
			var primary, secondary *TodoItem
			for _, item := range w.c.taskTracker.TodoList().Items() {
				switch {
				case item.ContractID != "analyze-pr":
				case item.ExecutionTarget.String() == "ollama/secondary":
					secondary = item
				default:
					primary = item
				}
			}
			if primary == nil || secondary == nil {
				t.Fatalf("review parts are missing: %v", dispatchErr)
			}
			// The other model's part is accepted in both cases.
			if primary.Status != TaskDone || !isVerifySuccess(primary.VerifyResult) || w.parts.Load() != 2 {
				t.Fatalf("primary part = %s after %d part turns", primary.Status, w.parts.Load())
			}
			if !tc.rejected {
				if dispatchErr != nil || secondary.Status != TaskDone {
					t.Fatalf("description was rejected: %v (%s)", dispatchErr, secondary.Detail)
				}
				var stored struct {
					Limitations []struct{ Kind, Impact string } `json:"limitations"`
				}
				if err := json.Unmarshal(secondary.TypedResult.StructuredPayload.Value, &stored); err != nil {
					t.Fatal(err)
				}
				if len(stored.Limitations) != 1 || stored.Limitations[0].Impact != description || stored.Limitations[0].Kind != "patch_redaction" {
					t.Fatalf("stored limitations = %+v", stored.Limitations)
				}
				if got := sha256HexBytes(secondary.TypedResult.StructuredPayload.Value); got != secondary.ExecutionReceipt.ResultPayloadSHA256 {
					t.Fatalf("receipt hash %s does not match the stored payload %s", secondary.ExecutionReceipt.ResultPayloadSHA256, got)
				}
				// The gap reaches the delivered report through the integration,
				// the independent verification and the final acceptance.
				for _, step := range []string{"prepare-discovery", "integrate-pr"} {
					if err := w.dispatch(step); err != nil {
						t.Fatal(err)
					}
				}
				w.finish(t)
				if report := w.c.LastRunResult().Response; !strings.Contains(report, strings.ReplaceAll(description, "_", `\_`)) {
					t.Fatalf("delivered report lost the limitation: %s", report)
				}
				assertPRPublicationCalls(t, w.logPath, false)
				return
			}
			if dispatchErr == nil || secondary.Status == TaskDone || secondary.TypedResult != nil && secondary.TypedResult.StructuredPayload != nil {
				t.Fatalf("unsafe description was stored: %v (%s)", dispatchErr, secondary.Status)
			}
			diagnostic := dispatchErr.Error() + "\n" + secondary.Detail
			for _, want := range []string{structuredPayloadInvalidCode, "/limitations/0/impact"} {
				if !strings.Contains(diagnostic, want) {
					t.Errorf("rejection lacks %q: %s", want, diagnostic)
				}
			}
			events, err := w.c.EventStore().ReadEvents()
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if strings.Contains(string(event.Payload), secret) {
					t.Fatalf("event %s stores the synthetic credential", event.Type)
				}
			}
			if strings.Contains(diagnostic, secret) {
				t.Fatalf("rejection repeats the synthetic credential: %s", diagnostic)
			}
			if w.repairs.Load() != 0 || w.reviews.Load() != 0 {
				t.Fatalf("rejection started %d repairs and %d reviews", w.repairs.Load(), w.reviews.Load())
			}
			w.assertNoDownstream(t)
			assertPRPublicationCalls(t, w.logPath, false)
		})
	}
}
