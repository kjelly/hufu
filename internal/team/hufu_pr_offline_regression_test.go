package team

import (
	"context"
	"encoding/json"
	"errors"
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

// Finish the primary review before cancelling the secondary model.
// Otherwise cancellation can legitimately stop both in-flight parts.
func finishPrimaryBeforeCancellation(session *TeamSession) {
	session.Config.MaxConcurrent = 1
}

// cancelRepair stops the selected step after the model receives its repair turn.
func (w *condenseWorkflow) cancelRepair(t *testing.T, step string) {
	t.Helper()
	run := w.ctx
	cancelled, cancel := context.WithCancel(run)
	t.Cleanup(cancel)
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
	if err := w.dispatch(step); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("cancelled repair returned %v", err)
	}
	w.ctx = run
	if repair.Calls() != 1 {
		t.Fatalf("repair turns = %d, want the cancelled one", repair.Calls())
	}
}

// previewRepair assesses a continuation the way `resume --dry-run` does: from
// the stored branch, on a coordinator that owns no journal and no provider.
func (w *condenseWorkflow) previewRepair(t *testing.T, taskID string, concurrency int, change func(*ResumeSource)) (*ResultCollectionRecoveryAssessment, error) {
	t.Helper()
	workspace := w.c.session.Workspace
	item := w.c.todoItemByID(taskID)
	branch, run := w.c.activeBranchID(), item.ExecutionReceipt.RunID
	source, err := ReadResumeSource(workspace, branch, run)
	if err != nil {
		t.Fatal(err)
	}
	head := source.eventHead
	if change != nil {
		change(source)
	}
	preview, err := NewDryRunCoordinator(DryRunCoordinatorParams{Session: cloneSession(w.c.session, workspace), Profile: w.c.ExecutionProfile(), DefaultProviderURL: w.serverURL + "/v1", MaxConcurrent: concurrency, NoNet: true})
	if err != nil {
		t.Fatal(err)
	}
	preview.projectDir = w.c.projectDir
	assessment, assessErr := preview.AssessResumeResultCollection(t.Context(), source, taskID)
	after, err := ReadResumeSource(workspace, branch, run)
	if err != nil || after.eventHead != head || after.eventHash != source.eventHash || after.sessionSHA256 != source.sessionSHA256 || preview.eventStore != nil {
		t.Fatalf("preview changed the stored branch: %v", err)
	}
	return assessment, assessErr
}

// continueRepair asks for the continuation through the resume entry point.
func (w *condenseWorkflow) continueRepair(taskID string) (int, error) {
	return w.c.ResumeInterruptedTasks(WithResultOnlyRepair(w.ctx, taskID))
}

func (w *condenseWorkflow) counts() [4]int32 {
	return [4]int32{w.parts.Load(), w.work.Load(), w.repairs.Load(), w.reviews.Load()}
}

// A cancellation during the repair turn keeps the accepted parts and dispatches
// nothing downstream. Reopening and previewing start no work. The explicit
// continuation repairs only the rejected summary and the review then reaches
// its acceptance without repeating a part, the integration or a submission.
func TestHufuPRCancelledCounterEvidenceRepairKeepsCompletedParts(t *testing.T) {
	w := startCondenseWorkflow(t)
	w.dispatchUntilIntegration(t)
	parts := w.acceptedParts(t)
	w.cancelRepair(t, "integrate-pr")
	stopped := w.item("integrate-pr")
	if stopped.Status != TaskError || stopped.TypedResult != nil && stopped.TypedResult.StructuredPayload != nil ||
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
	// The run context is still live: the refusal is the workflow's own.
	w.assertNoDownstream(t)
	if got, want := w.counts(), [4]int32{2, 1, 0, 0}; got != want {
		t.Fatalf("parts, work, provider repairs, reviews = %v, want %v", got, want)
	}
	receipt, calls := stopped.ExecutionReceipt, githubCalls(t, w.logPath)

	w.restart(t)
	forbidden := scriptWorker(failTurn(fmt.Errorf("model forbidden")))
	w.c.workerAgentOverride, w.c.repairAgentOverride = forbidden, forbidden
	if reopened := w.acceptedParts(t); !maps.Equal(reopened, parts) {
		t.Fatalf("reopened parts = %v, want %v", reopened, parts)
	}
	reopened := w.item("integrate-pr")
	if reopened.Status != TaskError || reopened.ExecutionReceipt == nil || reopened.ExecutionReceipt.RunID != receipt.RunID ||
		reopened.ExecutionReceipt.TranscriptRef != receipt.TranscriptRef || reopened.ResultCandidate == nil ||
		reopened.ResultCandidate.SHA256 != stopped.ResultCandidate.SHA256 {
		t.Fatalf("reopened integration = %s, receipt %+v", reopened.Status, reopened.ExecutionReceipt)
	}
	// Reopening keeps the cancellation: an ordinary resume starts nothing.
	if resumed, err := w.c.ResumeInterruptedTasks(w.ctx); err != nil || resumed != 0 {
		t.Fatalf("resume ran %d tasks (%v)", resumed, err)
	}
	w.assertNoDownstream(t)
	// The preview names the continuation, the retained work and the one turn
	// that the cancelled correction left unused.
	assessment, err := w.previewRepair(t, reopened.ID, w.c.maxConcurrent, nil)
	if err != nil || assessment.Disposition != RecoveryRepairSubmission || assessment.TurnsUsed != 1 || assessment.AdditionalTurns != 1 ||
		assessment.AcceptedTasks == nil || *assessment.AcceptedTasks < len(parts) || !assessment.ContinuesWorkflow {
		t.Fatalf("preview = %+v (%v), want one remaining repair turn", assessment, err)
	}
	if forbidden.Calls() != 0 || w.counts() != [4]int32{2, 1, 0, 0} || githubCalls(t, w.logPath) != calls {
		t.Fatalf("reopening or previewing repeated work: model=%d counts=%v", forbidden.Calls(), w.counts())
	}
	if w.item("integrate-pr").Status != TaskError {
		t.Fatal("the preview changed the cancelled task")
	}

	// The operator asks for the continuation. Only the repair model answers.
	w.c.repairAgentOverride = nil
	if resumed, err := w.continueRepair(reopened.ID); err != nil || resumed != 1 {
		t.Fatalf("continuation ran %d tasks: %v (%s)", resumed, err, w.item("integrate-pr").Detail)
	}
	repaired := w.item("integrate-pr")
	if repaired.Status != TaskDone || !isVerifySuccess(repaired.VerifyResult) {
		t.Fatalf("continued integration = %s (%s)", repaired.Status, repaired.Detail)
	}
	if forbidden.Calls() != 0 || w.counts() != [4]int32{2, 1, 1, 1} {
		t.Fatalf("continuation repeated work: worker=%d counts=%v, want one repair and one review", forbidden.Calls(), w.counts())
	}
	if repaired.ExecutionReceipt.RunID != receipt.RunID || repaired.ExecutionReceipt.TranscriptRef != receipt.TranscriptRef {
		t.Fatal("continuation replaced the original work receipt")
	}
	if continued := w.acceptedParts(t); !maps.Equal(continued, parts) {
		t.Fatalf("parts after the continuation = %v, want %v", continued, parts)
	}
	// Only the first summary changed; the rejected original stays reachable.
	assertCondensationTrace(t, w)
	history := repaired.ExecutionReceipt.RepairProvenance
	if len(history.History) != 2 || history.History[0].FailureReason != repairFailurePreparation || history.History[0].InvocationRunID != receipt.RunID ||
		!history.History[1].Success || len(history.OperatorGrants) != 1 || history.OperatorGrants[0].AdditionalAttempts != 1 {
		t.Fatalf("repair history lost the cancelled turn or its grant: %+v", history)
	}

	w.c.workerAgentOverride = w.worker()
	w.finish(t)
	if w.counts() != [4]int32{2, 1, 1, 1} {
		t.Fatalf("acceptance repeated completed work: %v", w.counts())
	}
	assertPRPublicationCalls(t, w.logPath, false)
	report, calls := w.c.LastRunResult().Response, githubCalls(t, w.logPath)

	// The stored review replays with the cancelled turn, the revision and the
	// grant, and offers no further repair.
	w.restart(t)
	assertCondensationTrace(t, w)
	replayed := w.item("integrate-pr")
	if !sameCanonicalEvidence(replayed.ExecutionReceipt.RepairProvenance, history) {
		t.Fatal("replay changed the repair history")
	}
	if replayed := w.acceptedParts(t); !maps.Equal(replayed, parts) {
		t.Fatalf("replayed parts = %v, want %v", replayed, parts)
	}
	source, err := ReadResumeSource(w.c.session.Workspace, "", "")
	if err != nil || source.Session.RunResult == nil || source.Session.RunResult.Response != report || source.Session.RunResult.Outcome != RunOutcomeCompleted {
		t.Fatalf("stored report differs from the delivered one: %v", err)
	}
	if _, err := w.continueRepair(replayed.ID); err == nil {
		t.Fatal("a finished integration accepted another repair grant")
	}
	if w.counts() != [4]int32{2, 1, 1, 1} || githubCalls(t, w.logPath) != calls {
		t.Fatalf("replay repeated completed work: %v", w.counts())
	}
}

// A continuation needs proof of the cancelled turn. Without it the preview and
// the resume entry point both refuse, name the failed check, and start no
// model, no worker tool and no GitHub call. A continuation that is cancelled
// again has spent the correction: the budget does not come back.
func TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof(t *testing.T) {
	w := startCondenseWorkflow(t)
	w.dispatchUntilIntegration(t)
	parts := w.acceptedParts(t)
	w.cancelRepair(t, "integrate-pr")
	stopped := w.item("integrate-pr")
	w.restart(t)
	forbidden := scriptWorker(failTurn(fmt.Errorf("model forbidden")))
	w.c.workerAgentOverride, w.c.repairAgentOverride = forbidden, forbidden
	id, calls := stopped.ID, githubCalls(t, w.logPath)
	task := func(source *ResumeSource) *TodoItem { return todoItemByID(source.Session.Tasks, id) }
	for _, tc := range []struct {
		name, check string
		concurrency int
		change      func(*ResumeSource)
	}{
		{name: "execution authorization changed", check: "policy", concurrency: w.c.maxConcurrent + 1},
		{name: "receipt missing", check: "target", change: func(source *ResumeSource) { task(source).ExecutionReceipt = nil }},
		{name: "receipt of another transcript", check: "sources", change: func(source *ResumeSource) {
			task(source).ExecutionReceipt.TranscriptRef = todoItemByID(source.Session.Tasks, "2").ExecutionReceipt.TranscriptRef
		}},
		{name: "input snapshot changed", check: "sources", change: func(source *ResumeSource) {
			source.Session.RunInputSnapshots[0].SnapshotHash = "sha256:" + strings.Repeat("0", 64)
		}},
		{name: "rejected submission replaced", check: "sources", change: func(source *ResumeSource) {
			task(source).ResultCandidate.SHA256 = strings.Repeat("0", 64)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			concurrency := tc.concurrency
			if concurrency == 0 {
				concurrency = w.c.maxConcurrent
			}
			assessment, err := w.previewRepair(t, id, concurrency, tc.change)
			if err != nil || assessment.Disposition != RecoveryBlocked || assessment.AdditionalTurns != 0 || assessment.ContinuesWorkflow ||
				!slices.ContainsFunc(assessment.Checks, func(check ResultCollectionRecoveryCheck) bool {
					return check.Code == tc.check && !check.Passed && check.Diagnostic != ""
				}) {
				t.Fatalf("preview = %+v (%v), want a refusal by the %s check", assessment, err, tc.check)
			}
		})
	}
	if forbidden.Calls() != 0 || w.counts() != [4]int32{2, 1, 0, 0} || githubCalls(t, w.logPath) != calls {
		t.Fatalf("a refused preview started work: model=%d counts=%v", forbidden.Calls(), w.counts())
	}

	// Another submission model, although admitted, is refused instead of ignored.
	if resumed, err := w.c.ResumeInterruptedTasks(WithResultRepairModel(WithResultOnlyRepair(w.ctx, id), "ollama/secondary")); err == nil ||
		!strings.Contains(err.Error(), "must retain its original target") || resumed != 0 {
		t.Fatalf("repair model selection: resumed=%d err=%v", resumed, err)
	}
	if item := w.item("integrate-pr"); item.Status != TaskError || len(item.ExecutionReceipt.RepairProvenance.OperatorGrants) != 0 || forbidden.Calls() != 0 {
		t.Fatalf("refused repair model left %s with %d model calls", item.Status, forbidden.Calls())
	}

	// The continuation is granted once and cancelled again before an answer.
	run := w.ctx
	cancelled, cancel := context.WithCancel(run)
	defer cancel()
	again := scriptWorker(scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		cancel()
		return nil, context.Canceled
	}})
	w.c.repairAgentOverride = again
	if err := w.c.startProviderExecutionBoundary(run); err != nil {
		t.Fatal(err)
	}
	w.ctx = withTestProtocolRepairInvocationContext(cancelled)
	resumed, err := w.continueRepair(id)
	w.ctx = run
	second := w.item("integrate-pr")
	if err == nil || again.Calls() != 1 || second.Status == TaskDone {
		t.Fatalf("second cancellation: resumed=%d err=%v status=%s", resumed, err, second.Status)
	}
	w.assertNoDownstream(t)

	w.restart(t)
	w.c.workerAgentOverride, w.c.repairAgentOverride = forbidden, forbidden
	spent := w.item("integrate-pr")
	proof := spent.ExecutionReceipt.RepairProvenance
	if spent.Status == TaskDone || spent.ResultCandidate == nil || spent.ResultCandidate.SHA256 != stopped.ResultCandidate.SHA256 ||
		proof.RepairAttempts != 2 || len(proof.History) != 2 || len(proof.OperatorGrants) != 1 {
		t.Fatalf("second cancellation lost the submission or its history: %s %+v", spent.Status, proof)
	}
	assessment, err := w.previewRepair(t, id, w.c.maxConcurrent, nil)
	if err != nil || assessment.Disposition != RecoveryBlocked || len(assessment.Checks) != 1 ||
		!strings.Contains(assessment.Checks[0].Diagnostic, errCancelledRepairSpent.Error()) {
		t.Fatalf("preview = %+v (%v), want the spent correction named", assessment, err)
	}
	if resumed, err := w.continueRepair(id); !errors.Is(err, errCancelledRepairSpent) || resumed != 0 {
		t.Fatalf("a spent correction was continued: resumed=%d err=%v", resumed, err)
	}
	if resumed, err := w.c.ResumeInterruptedTasks(w.ctx); resumed != 0 {
		t.Fatalf("ordinary resume ran %d tasks (%v)", resumed, err)
	}
	w.assertNoDownstream(t)
	if reopened := w.acceptedParts(t); !maps.Equal(reopened, parts) {
		t.Fatalf("parts after the refusals = %v, want %v", reopened, parts)
	}
	if forbidden.Calls() != 0 || w.counts() != [4]int32{2, 1, 0, 0} || githubCalls(t, w.logPath) != calls {
		t.Fatalf("a refusal started work: model=%d counts=%v", forbidden.Calls(), w.counts())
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

func TestHufuPRIntegrationUndeclaredNote(t *testing.T) {
	const pointer = "/structured_payload/findings_note"
	const claim = "The guard applies only to the cold-cache path."
	const withdraw = `{"edits":[{"operation":"remove","path":"` + pointer + `"}]}`
	const move = `{"edits":[{"operation":"move","from":"` + pointer + `","path":"/structured_payload/report"}]}`
	for _, tc := range []struct {
		name, note, edits, verdict string
		blocked                    bool
	}{
		{"valid", "", "", "", false},
		{"preserve claim", claim, move, reviewerEquivalent, false},
		{"formatting", "---", withdraw, reviewerEquivalent, false},
		{"lost claim", claim, withdraw, reviewerChanged, true},
		{"ambiguous", claim, move, reviewerUncertain, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startCondenseWorkflow(t)
			w.edits, w.repairPrompt, w.revision, w.verdict = tc.edits, pointer, tc.note, tc.verdict
			// Keep the full dual review as the valid control. For note repairs
			// only the secondary findings feed prCounterEvidencePayload. Submit
			// an empty primary review so discovery and verification don't have
			// to process six unrelated findings in every fresh workspace.
			if tc.note != "" {
				w.analyze = func(item *TodoItem, payload map[string]any) string {
					if item.ExecutionTarget.String() == "ollama/primary" {
						payload["findings"] = []map[string]any{}
					}
					return "success"
				}
			}
			var report string
			w.integrate = func(_ *TodoItem, read string) (map[string]any, string, error) {
				payload, err := prCounterEvidencePayload(w.c, read)
				if err == nil {
					report, _ = payload["report"].(string)
				}
				if err == nil && tc.note != "" {
					payload["findings_note"] = tc.note
				}
				return payload, "success", err
			}
			w.dispatchUntilIntegration(t)
			parts := w.acceptedParts(t)
			if len(parts) != 2 {
				t.Fatalf("accepted parts = %v, want both models", parts)
			}
			err := w.dispatch("integrate-pr")
			if (err != nil) != tc.blocked {
				t.Fatalf("integration: %v", err)
			}
			want := [4]int32{2, 1, 1, 1}
			if tc.note == "" {
				want = [4]int32{2, 1, 0, 0}
			}
			if w.counts() != want {
				t.Fatalf("calls %v want %v", w.counts(), want)
			}
			item := w.item("integrate-pr")
			if tc.blocked {
				if item.Status != TaskBlocked || item.ResultCandidate == nil || item.ResultCandidate.Prepared || validateResultRepairTarget(item) == nil {
					t.Fatal("missing bounded review stop")
				}
				doc := candidateArguments(t, w.c, item.ResultCandidate)
				if got, err := resolveJSONPointer(doc, pointer); err != nil || got != tc.note {
					t.Fatalf("lost original: %v %v", got, err)
				}
				w.assertNoDownstream(t)
			} else {
				if item.Status != TaskDone || !isVerifySuccess(item.VerifyResult) {
					t.Fatal("unverified integration")
				}
				if tc.edits == move {
					report += "\n" + claim
				}
				var payload map[string]any
				if err := json.Unmarshal(item.TypedResult.StructuredPayload.Value, &payload); err != nil {
					t.Fatal(err)
				}
				if _, present := payload["findings_note"]; present || payload["report"] != report {
					t.Fatalf("bad repaired payload %v", payload)
				}
				w.finish(t)
			}
			calls := githubCalls(t, w.logPath)
			w.restart(t)
			if tc.blocked {
				w.assertNoDownstream(t)
			}
			if !maps.Equal(parts, w.acceptedParts(t)) || w.counts() != want || w.item("integrate-pr").Status != item.Status || githubCalls(t, w.logPath) != calls {
				t.Fatal("replay changed accepted work")
			}
		})
	}
}
