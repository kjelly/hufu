package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/tools"
)

// condenseWorkflow drives a dual review whose integrator submits one rebuttal
// above the limit. Workers are scripted; the meaning review, and the repair
// turn unless overridden, go through the provider boundary.
type condenseWorkflow struct {
	c         *Coordinator
	ctx       context.Context
	serverURL string
	logPath   string
	entries   []prCounterEvidence
	edits     string       // the repair model's answer
	work      atomic.Int32 // integrator work turns, across restarts
	parts     atomic.Int32 // reviewer part turns, across restarts
	// Cite the short key returned by view_artifact instead of the full ID.
	citeReadKey bool
	// analyze, when set, adjusts one reviewer part's payload before submission
	// and returns the status to declare with it.
	analyze func(item *TodoItem, payload map[string]any) string
	// integrate and verify, when set, replace the scripted integration and
	// verification. integrate receives what the task read and also returns
	// the status to declare.
	integrate func(item *TodoItem, read string) (map[string]any, string, error)
	verify    func(ctx context.Context, item *TodoItem) (map[string]any, error)
	repairs   atomic.Int32
	reviews   atomic.Int32
	// What the repair turn must be told, the revision that the meaning review
	// must receive, and the review's answer.
	repairPrompt, revision, verdict string
	// requests holds every provider request body in order.
	requests []string
}

func startCondenseWorkflow(t *testing.T, configure ...func(*TeamSession)) *condenseWorkflow {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	w := &condenseWorkflow{edits: condenseEdits(condensedSummary), repairPrompt: "at most 400 characters", revision: condensedSummary, verdict: reviewerEquivalent}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(rw, `{"parameters":"num_ctx 131072","capabilities":["completion","tools"]}`)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var request struct {
			Model string `json:"model"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Error(err)
			return
		}
		w.requests = append(w.requests, string(body))
		if len(request.Tools) == 0 {
			w.reviews.Add(1)
			rw.Header().Set("Content-Type", "application/json")
			if !strings.Contains(string(body), w.revision) {
				t.Errorf("meaning review lacks the revision: %s", body)
			}
			if err := json.NewEncoder(rw).Encode(map[string]any{"id": "review", "object": "chat.completion", "created": 1, "model": request.Model,
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": w.verdict}}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}); err != nil {
				t.Error(err)
			}
			return
		}
		w.repairs.Add(1)
		if len(request.Tools) != 1 || request.Tools[0].Function.Name != submitResultToolName || !strings.Contains(string(body), w.repairPrompt) {
			t.Errorf("repair turn offered more than the edit: %s", body)
		}
		writePRCoordinatorTool(t, rw, request.Model, submitResultToolName, w.edits, 1)
	}))
	t.Cleanup(server.Close)
	checkout, logPath := fakePRLookupCheckout(t, nil)
	w.serverURL, w.logPath = server.URL, logPath
	w.c = newPRReviewCoordinator(t, checkout, server.URL, 0, 0, nil, configure...)
	w.ctx, _ = startPRReviewTestRun(t, w.c)
	w.c.workerAgentOverride = w.worker()
	return w
}

func condenseEdits(summary string) string {
	return fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, condensePath, summary)
}

func (w *condenseWorkflow) item(contract string) *TodoItem {
	for _, item := range w.c.taskTracker.TodoList().Items() {
		if item.ContractID == contract {
			return item
		}
	}
	return nil
}

func (w *condenseWorkflow) dispatch(id string) error {
	agents := map[string]string{"integrate-pr": "integrator", "integrate-followup": "integrator", "verify-findings": "finding-verifier"}
	name := agents[id]
	if name == "" {
		name = "reviewer"
	}
	output, err := w.c.ExecuteTasks(w.ctx, []TaskDef{{Agent: name, ContractID: id, Goal: id}})
	if err != nil {
		if item := w.item(id); item != nil && item.ExecutionReceipt != nil && item.ExecutionReceipt.RepairProvenance != nil {
			return fmt.Errorf("%s: %w (repair: %s; hint: %s)", id, err, item.ExecutionReceipt.RepairProvenance.Error, candidateReviewHint(item))
		}
		return fmt.Errorf("%s: %w (%s)", id, err, output)
	}
	return nil
}

func (w *condenseWorkflow) worker() *scriptedWorker {
	return scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		item := w.c.todoItemByID(id)
		view := w.c.gatePolicyTools([]fantasy.AgentTool{tools.NewArtifactViewTool(tools.WithArtifactOpener(w.c.openArtifactRef))})[0]
		var text strings.Builder
		var steps []fantasy.StepResult
		for _, ref := range item.WorksetBinding.Inputs {
			for offset := int64(0); offset == 0 || offset < ref.Bytes; offset += 16384 {
				read, err := runScriptedCall(ctx, call, view, fmt.Sprint("read-", len(steps)), fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":%d,"byte_limit":16384}`, ref.ID, offset))
				if err != nil {
					return nil, err
				}
				steps = append(steps, read)
				observed, isError := toolResultOutputText(read.Content.ToolResults()[0].Result)
				if isError {
					return nil, fmt.Errorf("read PR artifact: %s", observed)
				}
				text.WriteString(observed)
			}
		}
		var payload map[string]any
		status := "success"
		switch item.ContractID {
		case "analyze-pr":
			payload = hufuPRDiscoveryFixture(item, 9, true, false)
			payload["context_status"], payload["requests"] = "sufficient", []any{}
			if w.citeReadKey {
				key := issuedEvidenceKey.FindString(text.String())
				if key == "" {
					return nil, fmt.Errorf("review read returned no evidence key")
				}
				for _, finding := range payload["findings"].([]map[string]any) {
					finding["evidence"] = []string{key}
				}
			}
			w.parts.Add(1)
			if w.analyze != nil {
				status = w.analyze(item, payload)
			}
		case "integrate-pr", "integrate-followup":
			w.work.Add(1)
			var err error
			if w.integrate != nil {
				if payload, status, err = w.integrate(item, text.String()); err != nil {
					return nil, err
				}
				break
			}
			if payload, err = prCounterEvidencePayload(w.c, text.String()); err != nil {
				return nil, err
			}
			first := payload["counter_evidence"].([]prCounterEvidence)[0]
			second := first
			analysis, _, _ := strings.Cut(first.Candidate, "/")
			first.Summary, second.Summary = condensationText(415), condensationText(352)
			second.Candidate = analysis + "/1"
			w.entries = []prCounterEvidence{first, second}
			payload["counter_evidence"] = w.entries
		default:
			verify := w.verify
			if verify == nil {
				verify = func(ctx context.Context, item *TodoItem) (map[string]any, error) {
					return hufuPRVerificationFixture(ctx, w.c, item, false)
				}
			}
			var err error
			if payload, err = verify(ctx, item); err != nil {
				return nil, err
			}
		}
		report, err := json.Marshal(map[string]any{"status": status, "summary": "Reviewed evidence", "structured_payload": payload})
		if err != nil {
			return nil, err
		}
		submit := w.c.gatePolicyTools([]fantasy.AgentTool{&submitResultTool{coordinator: w.c, todoID: id}})[0]
		// A model submits in a later step than its reads. The runtime prepares
		// that step and only then accepts the reads as complete.
		if call.PrepareStep != nil {
			if ctx, _, err = call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{Steps: steps, StepNumber: len(steps), Model: new(rejectedResultStreamModel), Messages: call.Messages}); err != nil {
				return nil, err
			}
		}
		submitted, err := runScriptedCall(ctx, call, submit, "submit", string(report))
		return &fantasy.AgentResult{Steps: append(steps, submitted)}, err
	}})
}

// runScriptedCall runs one tool call and reports it, with its runtime
// metadata, as a provider step. The transcript and the failure classification
// then see the same evidence as for a real model.
func runScriptedCall(ctx context.Context, call fantasy.AgentStreamCall, tool fantasy.AgentTool, id, input string) (fantasy.StepResult, error) {
	name := tool.Info().Name
	request := fantasy.ToolCallContent{ToolCallID: id, ToolName: name, Input: input}
	if call.OnToolCall != nil {
		if err := call.OnToolCall(request); err != nil {
			return fantasy.StepResult{}, err
		}
	}
	response, err := tool.Run(ctx, fantasy.ToolCall{ID: id, Name: name, Input: input})
	if err != nil {
		return fantasy.StepResult{}, err
	}
	outcome := fantasy.ToolResultContent{ToolCallID: id, ToolName: name, ClientMetadata: response.Metadata, Result: fantasy.ToolResultOutputContentText{Text: response.Content}}
	if response.IsError {
		outcome.Result = fantasy.ToolResultOutputContentError{Error: errors.New(response.Content)}
	}
	if call.OnToolResult != nil {
		if err := call.OnToolResult(outcome); err != nil {
			return fantasy.StepResult{}, err
		}
	}
	return fantasy.StepResult{Response: fantasy.Response{Content: fantasy.ResponseContent{request, outcome}}}, nil
}

// restart replaces the coordinator with one built only from durable state.
func (w *condenseWorkflow) restart(t *testing.T, assignments ...RunInputAssignment) {
	t.Helper()
	workspace, profile, checkout := w.c.session.Workspace, w.c.ExecutionProfile(), w.c.projectDir
	session, runID := cloneSession(w.c.session, workspace), w.c.executionRunID
	if err := w.c.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := ReadResumeSource(workspace, "", runID)
	if err != nil {
		t.Fatal(err)
	}
	next := newPRProviderCoordinator(t, session, w.serverURL, assignments...)
	next.SetRunInputInvocationDir(checkout)
	next.SetExecutionProfile(profile)
	if err := next.AuthorizeSessionRestore(source); err != nil {
		t.Fatal(err)
	}
	next.SetSessionData(source.Session)
	ctx, endRun := next.beginInvocationExecutionRun(t.Context())
	t.Cleanup(endRun)
	if err := next.AdmitExecutionPolicy(); err != nil {
		t.Fatal(err)
	}
	if err := next.selectRecoveryRunInputSnapshot(next.RunInputSnapshot()); err != nil {
		t.Fatal(err)
	}
	w.c, w.ctx = next, ctx
	next.workerAgentOverride = w.worker()
}

// finish runs the independent verification of the candidates and the final
// acceptance on the accepted integration result.
func (w *condenseWorkflow) finish(t *testing.T) {
	t.Helper()
	w.finishAfter(t, "prepare-followup", "collect-finding-context", "verify-findings")
}

// finishAfter runs steps, then the report, the publication check and the
// final acceptance.
func (w *condenseWorkflow) finishAfter(t *testing.T, steps ...string) {
	t.Helper()
	for _, step := range append(steps, "collect-more-1", "collect-more-2", "finish-finding-review", "publish-pr-review", "verify-pr-publication") {
		if err := w.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	finish, err := (&finishTool{coordinator: w.c}).Run(w.ctx, fantasy.ToolCall{Input: `{"response":"Reviewed."}`})
	if err != nil || finish.IsError {
		t.Fatalf("finish: %v (%s)", err, finish.Content)
	}
	if final := w.c.LastRunResult(); final == nil || final.Outcome != RunOutcomeCompleted || !final.GoalSatisfied {
		t.Fatalf("final acceptance = %+v", final)
	}
}

func TestHufuPRCondensedCounterEvidenceReachesAcceptance(t *testing.T) {
	w := startCondenseWorkflow(t)
	for _, step := range []string{"fetch-pr", "analyze-pr", "prepare-discovery", "integrate-pr"} {
		if err := w.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	integration := w.item("integrate-pr")
	if integration.Status != TaskDone || !isVerifySuccess(integration.VerifyResult) {
		t.Fatalf("integration = %s (%s)", integration.Status, integration.Detail)
	}
	if w.work.Load() != 1 || w.repairs.Load() != 1 || w.reviews.Load() != 1 {
		t.Fatalf("work=%d repairs=%d reviews=%d, want one each", w.work.Load(), w.repairs.Load(), w.reviews.Load())
	}
	w.finish(t)
	assertPRPublicationCalls(t, w.logPath, false)

	calls, err := os.ReadFile(w.logPath)
	if err != nil {
		t.Fatal(err)
	}
	w.restart(t)
	assertCondensationTrace(t, w)
	if after, err := os.ReadFile(w.logPath); err != nil || !slices.Equal(calls, after) || w.work.Load() != 1 || w.repairs.Load() != 1 || w.reviews.Load() != 1 {
		t.Fatalf("replay repeated completed work: %v", err)
	}
	assertVerifierPlanReplay(t, w)
}

func TestHufuPRCondensedCounterEvidenceSurvivesInterruption(t *testing.T) {
	w := startCondenseWorkflow(t)
	for _, step := range []string{"fetch-pr", "analyze-pr", "prepare-discovery"} {
		if err := w.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	// The reviewed revision is durable, then its commit is interrupted.
	w.c.repairAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		id, _ := ctx.Value(todoIDKey{}).(string)
		tool := &submitResultTool{coordinator: w.c, todoID: id, candidate: cloneResultCandidate(w.c.todoItemByID(id).ResultCandidate), sink: interruptedCandidateCommitSink{}}
		step, err := runScriptedCall(ctx, call, w.c.gatePolicyTools([]fantasy.AgentTool{tool})[0], "repair", w.edits)
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{step}}, err
	}})
	// A scripted repair turn starts no provider access of its own.
	if err := w.c.startProviderExecutionBoundary(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.ctx = withTestProtocolRepairInvocationContext(w.ctx)
	interruption := w.dispatch("integrate-pr")
	if interruption == nil {
		t.Fatal("interrupted commit completed the task")
	}
	stopped := w.item("integrate-pr")
	if stopped.Status == TaskDone || stopped.ResultCandidate == nil || !stopped.ResultCandidate.Prepared {
		t.Fatalf("interruption lost the reviewed revision: %v", interruption)
	}
	receipt := stopped.ExecutionReceipt

	w.restart(t)
	forbidden := scriptWorker(failTurn(errors.New("model forbidden")))
	w.c.workerAgentOverride, w.c.repairAgentOverride = forbidden, forbidden
	if _, err := w.c.ResumeInterruptedTasks(WithResultOnlyRepair(w.ctx, stopped.ID)); err != nil {
		t.Fatal(err)
	}
	resumed := w.item("integrate-pr")
	if resumed.Status != TaskDone || !isVerifySuccess(resumed.VerifyResult) {
		t.Fatalf("resumed integration = %s (%s)", resumed.Status, resumed.Detail)
	}
	if forbidden.Calls() != 0 || w.work.Load() != 1 || w.reviews.Load() != 1 {
		t.Fatalf("restart repeated work: model=%d work=%d reviews=%d", forbidden.Calls(), w.work.Load(), w.reviews.Load())
	}
	if resumed.ExecutionReceipt.RunID != receipt.RunID || resumed.ExecutionReceipt.TranscriptRef != receipt.TranscriptRef {
		t.Fatal("restart replaced the original work receipt")
	}
	assertCondensationTrace(t, w)
	w.c.workerAgentOverride, w.c.repairAgentOverride = w.worker(), nil
	w.finish(t)
	if w.work.Load() != 1 || w.repairs.Load() != 0 || w.reviews.Load() != 1 {
		t.Fatalf("work=%d repairs=%d reviews=%d after acceptance", w.work.Load(), w.repairs.Load(), w.reviews.Load())
	}
}

func TestHufuPRCounterEvidenceStillOverLimitStopsWithReason(t *testing.T) {
	w := startCondenseWorkflow(t)
	w.edits = condenseEdits("Short: " + condensationText(394))
	for _, step := range []string{"fetch-pr", "analyze-pr", "prepare-discovery"} {
		if err := w.dispatch(step); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.dispatch("integrate-pr"); err == nil {
		t.Fatal("an overlength revision completed the task")
	}
	stopped := w.item("integrate-pr")
	if w.work.Load() != 1 || w.repairs.Load() != 1 || w.reviews.Load() != 0 {
		t.Fatalf("work=%d repairs=%d reviews=%d, want 1, 1 and 0", w.work.Load(), w.repairs.Load(), w.reviews.Load())
	}
	provenance := stopped.ExecutionReceipt.RepairProvenance
	if stopped.Status != TaskBlocked || provenance == nil || provenance.FailureReason != RepairFailureInvalidSchema ||
		!strings.Contains(provenance.Error, condensePath+" has 401 characters, above the limit of 400") {
		t.Fatalf("stop does not explain the exhausted repair: %s %+v", stopped.Status, provenance)
	}
	original, err := resolveJSONPointer(candidateArguments(t, w.c, stopped.ResultCandidate), condensePath)
	if err != nil || original != w.entries[0].Summary || stopped.ResultCandidate.Version != 1 {
		t.Fatalf("original candidate was not kept: %v (%v)", original, err)
	}
}

// assertCondensationTrace checks the accepted entries and that the original
// wording is still reachable from durable events.
func assertCondensationTrace(t *testing.T, w *condenseWorkflow) {
	t.Helper()
	integration := w.item("integrate-pr")
	var stored struct {
		Entries []prCounterEvidence `json:"counter_evidence"`
	}
	if err := json.Unmarshal(integration.TypedResult.StructuredPayload.Value, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Entries) != 2 || stored.Entries[0].Summary != condensedSummary || stored.Entries[1].Summary != w.entries[1].Summary ||
		stored.Entries[0].Candidate != w.entries[0].Candidate || stored.Entries[1].Candidate != w.entries[1].Candidate {
		t.Fatalf("accepted entries = %+v", stored.Entries)
	}
	store, err := OpenEventStoreReadOnly(w.c.session.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	var versions []ResultCandidate
	for _, event := range events {
		if event.Type != string(EventTaskResultCandidate) || event.TaskID != integration.ID {
			continue
		}
		var candidate ResultCandidate
		if err := json.Unmarshal(event.Payload, &candidate); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, candidate)
	}
	if len(versions) != 2 || versions[1].ParentSHA256 != versions[0].SHA256 || versions[1].SHA256 != integration.ResultCandidate.SHA256 {
		t.Fatalf("candidate chain = %+v", versions)
	}
	for i, want := range []string{w.entries[0].Summary, condensedSummary} {
		got, err := resolveJSONPointer(candidateArguments(t, w.c, &versions[i]), condensePath)
		if err != nil || got != want {
			t.Fatalf("candidate version %d holds %v (%v), want %q", i+1, got, err, want)
		}
	}
	records, err := ProjectDecisionPrimitiveResults(events)
	if err != nil || len(records) != 1 || records[0].Name != condensationReviewName || records[0].TaskID != integration.ID {
		t.Fatalf("meaning reviews = %+v (%v)", records, err)
	}
}
