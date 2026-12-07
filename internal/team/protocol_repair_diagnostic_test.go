package team

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
)

func TestProtocolFailurePreservesStoppingSubmissionEvidence(t *testing.T) {
	for _, reason := range []RepairFailureReason{RepairFailureContract, RepairFailureSource} {
		t.Run(string(reason), func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			const diagnostic = "second submission failed its bound contract"
			const callID = "reused-submit"
			worker := scriptWorker(scriptedTurn{stream: func(_ context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				var steps []fantasy.StepResult
				for _, response := range []fantasy.ToolResponse{
					submissionFailureResponse(RepairFailureInvalidSchema, "first submission had an invalid status"),
					submissionFailureResponse(reason, diagnostic),
				} {
					input := submitResultCall(callID, `{"status":"success","summary":"reviewed"}`)
					if err := call.OnToolCall(input); err != nil {
						return nil, err
					}
					result := submitResultOutcome(callID, response.Content)
					result.ClientMetadata = response.Metadata
					if err := call.OnToolResult(result); err != nil {
						return nil, err
					}
					steps = append(steps, fantasy.StepResult{Response: fantasy.Response{Content: fantasy.ResponseContent{input, result}}})
				}
				return &fantasy.AgentResult{Steps: steps}, nil
			}})
			c.workerAgentOverride = worker
			if _, err := c.executeTask(withTestProtocolRepairInvocationContext(t.Context()), task, id); err == nil {
				t.Fatal("terminal rejection was accepted")
			}
			item := todoByID(t, c, id)
			if worker.Calls() != 1 || item.Status != TaskBlocked || item.ExecutionReceipt == nil {
				t.Fatalf("wanted a blocked task after two submissions in one stream; streams=%d, status=%s", worker.Calls(), item.Status)
			}
			proof := item.ExecutionReceipt.RepairProvenance
			if proof == nil || proof.Attempted || proof.FailureReason != reason || proof.Error != diagnostic {
				t.Errorf("repair provenance did not retain the stopping rejection: %+v", proof)
			}
			event := item.FailureEvent
			if event == nil || event.FailureClass != FailureProtocol || event.Command != submitResultToolName ||
				event.FailedStepID != callID || event.ReceiptID != proof.SubmissionReceiptID || event.ReceiptID == "" || event.Stderr != diagnostic {
				t.Errorf("failure event did not bind the stopping submission receipt: %+v", event)
			}
			first, ok := c.executionStepReceiptRegistry().Get(submissionToolReceiptID(id, 1, 0, 1, callID))
			if !ok || first.ID == proof.SubmissionReceiptID || first.Stderr != "first submission had an invalid status" {
				t.Errorf("original receipt was lost: %+v", first)
			}
		})
	}
}

func TestProtocolFailureBindsReceiptAfterSameStepCallIDReuse(t *testing.T) {
	c, id, task := toolEvidenceRepairFixture(t)
	const diagnostic = "first submission stopped the turn"
	const input = `{"status":"success","summary":"first submission"}`
	worker := scriptWorker(scriptedTurn{stream: func(_ context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		first := submitResultCall("A", input)
		second := submitResultCall("B", `{"status":"success","summary":"another submission"}`)
		last := submitResultCall("A", `{"status":"success","summary":"duplicate ID submission"}`)
		for _, toolCall := range []fantasy.ToolCallContent{first, second, last} {
			if err := call.OnToolCall(toolCall); err != nil {
				return nil, err
			}
		}
		var results []fantasy.ToolResultContent
		for index, toolCall := range []fantasy.ToolCallContent{first, second, last} {
			response := submissionFailureResponse(ignoredSiblingSubmission, "sibling submission ignored")
			if index == 0 {
				response = submissionFailureResponse(RepairFailureContract, diagnostic)
			}
			result := submitResultOutcome(toolCall.ToolCallID, response.Content)
			result.ClientMetadata = response.Metadata
			if err := call.OnToolResult(result); err != nil {
				return nil, err
			}
			results = append(results, result)
		}
		// Fantasy sorts returned results using the last position of each
		// call ID. Callbacks ran in A/B/A order, while history has B/A/A.
		content := fantasy.ResponseContent{first, second, last, results[1], results[0], results[2]}
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{{Response: fantasy.Response{Content: content}}}}, nil
	}})
	c.workerAgentOverride = worker
	if _, err := c.executeTask(withTestProtocolRepairInvocationContext(t.Context()), task, id); err == nil {
		t.Fatal("terminal rejection was accepted")
	}
	item := todoByID(t, c, id)
	receiptID := submissionToolReceiptID(id, 1, 0, 1, "A")
	if item.Status != TaskBlocked || item.FailureEvent == nil || item.FailureEvent.ReceiptID != receiptID ||
		item.FailureEvent.FailedStepID != "A" || item.FailureEvent.Stderr != diagnostic {
		t.Fatalf("failure event did not bind the first call's receipt: %+v", item.FailureEvent)
	}
	receipt, ok := c.executionStepReceiptRegistry().Get(receiptID)
	if !ok || receipt.InputSHA256 != sha256HexBytes([]byte(input)) {
		t.Fatalf("receipt did not retain the first call's input: %+v", receipt)
	}
	for _, sibling := range []string{submissionToolReceiptID(id, 1, 0, 1, "B"), submissionToolReceiptID(id, 1, 0, 2, "A")} {
		if receipt, ok := c.executionStepReceiptRegistry().Get(sibling); !ok || receipt.Stderr != "sibling submission ignored" {
			t.Fatalf("duplicate ID lost a sibling receipt: %+v", receipt)
		}
	}
}

func TestResumeSettlesCheckpointedStoppingWorkerSubmission(t *testing.T) {
	c, id, task := toolEvidenceRepairFixture(t)
	workspace := c.session.Workspace
	store, err := NewEventStore(workspace, c.executionRunID, "session-worker-stop")
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	t.Cleanup(func() { _ = store.Close() })
	c.SetEventJournal(eventStoreJournal{store: store})
	if _, err := c.admitTaskOccurrence(t.Context(), todoByID(t, c, id), id, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.emitTaskEventsFromCheckpoint(c.taskTracker.TodoList().Items()); err != nil {
		t.Fatal(err)
	}
	if err := c.commitTaskTransitionFromCurrent(t.Context(), id, TaskInProgress, "attempt started", "", nil); err != nil {
		t.Fatal(err)
	}
	const callID = "stopping-worker-submit"
	const diagnostic = "authorized source is unavailable"
	c.setCurrentTaskAttempt(id, 1)
	identity, ok := c.activeTaskResultOccurrence(id)
	if !ok {
		t.Fatal("no original worker occurrence")
	}
	ctx := context.WithValue(withSubmitResultRuntimeIdentity(t.Context(), identity), submissionReceiptOrdinalKey{}, 1)
	if err := c.recordActualToolReceipt(ctx, id, 1, callID, submitResultToolName, "{}", diagnostic, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	receiptID := submissionToolReceiptID(id, 1, 0, 1, callID)
	if err := c.setAttemptReceipt(id, &ExecutionReceipt{
		TaskID: id, RunID: c.executionRunID, Attempt: 1, ProducerID: task.Agent,
		WorkSubmissionFailure: RepairFailureSource,
		RepairProvenance: &RepairProvenance{
			FailureReason: RepairFailureSource, Error: diagnostic, SubmissionReceiptID: receiptID,
		},
	}); err != nil {
		t.Fatal(err)
	}
	// The test coordinator has no session change hook. Publish the same
	// in-progress projection that saveCheckpoint emits in production.
	if err := c.emitTaskEventsFromCheckpoint(c.taskTracker.TodoList().Items()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := newTestCoordinator(t)
	restarted.session.Workspace = workspace
	restarted.executionRunID = "run-after-worker-stop"
	reopened, err := NewEventStore(workspace, restarted.executionRunID, "session-worker-stop")
	if err != nil {
		t.Fatal(err)
	}
	restarted.eventStore = reopened
	t.Cleanup(func() { _ = reopened.Close() })
	restarted.SetEventJournal(eventStoreJournal{store: reopened})
	events, err := reopened.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	restarted.taskTracker.TodoList().Restore(ReduceToTodoList(events))
	if item := todoByID(t, restarted, id); item.Status != TaskInProgress || item.ExecutionReceipt == nil {
		t.Fatalf("expected unfinished terminal worker checkpoint: %+v", item)
	}
	worker, repair := scriptWorker(), scriptWorker()
	restarted.workerAgentOverride, restarted.repairAgentOverride = worker, repair
	resumed, err := restarted.ResumeInterruptedTasks(withTestProtocolRepairInvocationContext(t.Context()))
	item := todoByID(t, restarted, id)
	event := item.FailureEvent
	if resumed != 1 || err == nil || worker.Calls() != 0 || repair.Calls() != 0 || item.Status != TaskBlocked ||
		event == nil || event.ReceiptID != receiptID || event.FailedStepID != callID || event.ExitCode == nil || *event.ExitCode != 1 || event.Stderr != diagnostic {
		t.Fatalf("resume lost the stopping receipt or replayed work: resumed=%d, err=%v, worker=%d, repair=%d, status=%s, event=%+v",
			resumed, err, worker.Calls(), repair.Calls(), item.Status, event)
	}
}

func TestProtocolRepairPersistsExhaustedSubmissionEvidence(t *testing.T) {
	c, id, task := toolEvidenceRepairFixture(t)
	store, err := NewEventStore(c.session.Workspace, c.executionRunID, "session-repair-evidence")
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	t.Cleanup(func() { _ = store.Close() })
	c.SetEventJournal(eventStoreJournal{store: store})
	if _, err := c.admitTaskOccurrence(t.Context(), todoByID(t, c, id), id, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.emitTaskEventsFromCheckpoint(c.taskTracker.TodoList().Items()); err != nil {
		t.Fatal(err)
	}
	worker := scriptWorker(observedDocumentTurn(t))
	c.workerAgentOverride = worker
	const callID = "reused-submit"
	var diagnostics []string
	reject := func(input string) scriptedTurn {
		return scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
			toolCall := submitResultCall(callID, input)
			if err := call.OnToolCall(toolCall); err != nil {
				return nil, err
			}
			response, err := (&submitResultTool{coordinator: c, todoID: id}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: input})
			if err != nil || submissionFailureMetadata(response.Metadata) != RepairFailureInvalidSchema {
				t.Fatalf("wanted an invalid schema submission, response=%+v err=%v", response, err)
			}
			diagnostics = append(diagnostics, response.Content)
			result := submitResultOutcome(callID, response.Content)
			result.ClientMetadata = response.Metadata
			if err := call.OnToolResult(result); err != nil {
				return nil, err
			}
			return &fantasy.AgentResult{Steps: []fantasy.StepResult{{Response: fantasy.Response{Content: fantasy.ResponseContent{toolCall, result}}}}}, nil
		}}
	}
	repair := scriptWorker(
		reject(`{"status":"invalid","summary":"reviewed"}`),
		reject(`{"status":"success","summary":42}`),
	)
	c.repairAgentOverride = repair
	_, runErr := c.executeTask(withTestProtocolRepairInvocationContext(t.Context()), task, id)
	if runErr == nil {
		t.Fatal("exhausted invalid submissions were accepted")
	}
	item := todoByID(t, c, id)
	if worker.Calls() != 1 || repair.Calls() != 2 || item.Status != TaskBlocked || item.ExecutionReceipt == nil {
		t.Fatalf("wanted one worker and two repairs ending in a block; worker=%d, repair=%d, status=%s, err=%v", worker.Calls(), repair.Calls(), item.Status, runErr)
	}
	if len(diagnostics) != 2 || diagnostics[1] == "" || diagnostics[0] == diagnostics[1] {
		t.Fatalf("expected distinct submission rejections: %v", diagnostics)
	}
	proof := item.ExecutionReceipt.RepairProvenance
	if proof == nil || proof.Error != diagnostics[1] || len(proof.History) != 2 {
		t.Fatalf("repair provenance omitted the final rejection: %+v", proof)
	}
	firstReceiptID := proof.History[0].SubmissionReceiptID
	finalReceiptID := proof.History[1].SubmissionReceiptID
	if firstReceiptID == "" || finalReceiptID == "" || firstReceiptID == finalReceiptID {
		t.Fatalf("reused provider ID collided between repair submissions: %+v", proof.History)
	}
	for index, receiptID := range []string{firstReceiptID, finalReceiptID} {
		receipt, ok := c.executionStepReceiptRegistry().Get(receiptID)
		if !ok || receipt.RunID != c.executionRunID || receipt.TaskID != id || receipt.Attempt != item.ExecutionReceipt.Attempt ||
			receipt.RepairAttempt != index+1 || receipt.StepID != callID || receipt.Stderr != diagnostics[index] {
			t.Fatalf("rejection %d lost its worker occurrence: %+v", index+1, receipt)
		}
	}
	event := item.FailureEvent
	if event == nil || event.FailureType != "validation" || event.FailedStepID != callID || event.ReceiptID != finalReceiptID || event.Stderr != diagnostics[1] {
		t.Fatalf("failure event omitted the stopping receipt: %+v", event)
	}
	events, err := store.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	replayed := ReduceToTodoList(events)
	if len(replayed) != 1 || replayed[0].FailureEvent == nil || replayed[0].FailureEvent.ReceiptID != finalReceiptID ||
		replayed[0].FailureEvent.FailedStepID != callID || replayed[0].FailureEvent.Stderr != diagnostics[1] {
		t.Fatalf("replay lost the stopping rejection: %+v", replayed)
	}
}

func TestProtocolRepairRestartsWithStoppingSubmissionEvidence(t *testing.T) {
	c, id, task := toolEvidenceRepairFixture(t)
	workspace := c.session.Workspace
	store, err := NewEventStore(workspace, c.executionRunID, "session-repair-restart")
	if err != nil {
		t.Fatal(err)
	}
	c.eventStore = store
	t.Cleanup(func() { _ = store.Close() })
	c.SetEventJournal(eventStoreJournal{store: store})
	if _, err := c.admitTaskOccurrence(t.Context(), todoByID(t, c, id), id, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.emitTaskEventsFromCheckpoint(c.taskTracker.TodoList().Items()); err != nil {
		t.Fatal(err)
	}
	if err := c.commitTaskTransitionFromCurrent(t.Context(), id, TaskProtocolIncomplete, "report needs correction", "report", nil); err != nil {
		t.Fatal(err)
	}
	c.setCurrentTaskAttempt(id, 1)
	identity, ok := c.activeTaskResultOccurrence(id)
	if !ok {
		t.Fatal("no original worker occurrence")
	}
	ctx := withSubmitResultRuntimeIdentity(t.Context(), identity)
	ctx = context.WithValue(ctx, protocolRepairAttemptKey{}, 2)
	ctx = context.WithValue(ctx, submissionReceiptOrdinalKey{}, 1)
	const callID = "final-rejected-submission"
	const input = `{"status":"success","summary":42}`
	response, err := (&submitResultTool{coordinator: c, todoID: id}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: input})
	if err != nil || submissionFailureMetadata(response.Metadata) != RepairFailureInvalidSchema {
		t.Fatalf("wanted a schema rejection: %+v, %v", response, err)
	}
	if err := c.recordActualToolReceipt(ctx, id, 1, callID, submitResultToolName, input, response.Content, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	receiptID := submissionToolReceiptID(id, 1, 2, 1, callID)
	history := []RepairAttemptProvenance{
		{Attempt: 1, FailureReason: RepairFailureInvalidSchema, Error: "previous rejection"},
		{Attempt: 2, FailureReason: RepairFailureInvalidSchema, Error: response.Content, SubmissionReceiptID: receiptID},
	}
	if err := c.checkpointProtocolRepairAttempt(todoByID(t, c, id), task.Agent, "repair", history, nil, false, RepairFailureInvalidSchema, nil); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := newTestCoordinator(t)
	restarted.session.Workspace = workspace
	restarted.executionRunID = "run-after-repair-crash"
	reopened, err := NewEventStore(workspace, restarted.executionRunID, "session-repair-restart")
	if err != nil {
		t.Fatal(err)
	}
	restarted.eventStore = reopened
	t.Cleanup(func() { _ = reopened.Close() })
	restarted.SetEventJournal(eventStoreJournal{store: reopened})
	events, err := reopened.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	restarted.taskTracker.TodoList().Restore(ReduceToTodoList(events))
	checkpoint := todoByID(t, restarted, id)
	proof := checkpoint.ExecutionReceipt.RepairProvenance
	if checkpoint.Status != TaskProtocolIncomplete || proof == nil || proof.RepairAttempts != 2 || proof.Error != response.Content {
		t.Fatalf("expected an exhausted repair checkpoint before terminalization: status=%s proof=%+v", checkpoint.Status, proof)
	}
	worker := scriptWorker()
	repair := scriptWorker()
	restarted.workerAgentOverride = worker
	restarted.repairAgentOverride = repair
	if _, err := restarted.resumeProtocolIncompleteResult(t.Context(), task, checkpoint); err == nil {
		t.Fatal("expected exhausted repair to stop")
	}
	blocked := todoByID(t, restarted, id)
	event := blocked.FailureEvent
	if worker.Calls() != 0 || repair.Calls() != 0 || blocked.Status != TaskBlocked || event == nil || event.ReceiptID != receiptID ||
		event.FailedStepID != callID || event.ExitCode == nil || *event.ExitCode != 1 || event.Stderr != response.Content {
		t.Fatalf("restart lost the stopping receipt or replayed work: worker=%d repair=%d status=%s event=%+v", worker.Calls(), repair.Calls(), blocked.Status, event)
	}
}

func TestProtocolRepairFailureProjectsCurrentValidationEvidence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		class          TaskFailureClass
		repairSuccess  bool
		reason         RepairFailureReason
		wantSubmission bool
	}{
		{name: "failed schema repair", class: FailureProtocol, reason: RepairFailureInvalidSchema, wantSubmission: true},
		{name: "later execution failure", class: FailureExecution, reason: RepairFailureInvalidSchema},
		{name: "successful repair is historical", class: FailureProtocol, repairSuccess: true, reason: RepairFailureInvalidSchema},
		{name: "other repair failure", class: FailureProtocol, reason: RepairFailureNoToolCall},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &Coordinator{taskTracker: NewTaskTracker(), projectDir: "/workspace"}
			item := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "inspect and report"}})[0]
			c.setCurrentTaskAttempt(item.ID, 1)
			registry := c.executionStepReceiptRegistry()
			if err := registry.Record(ExecutionStepReceipt{
				ID: "read-rejection", TaskID: item.ID, Attempt: 1, StepID: "read", Tool: "view",
				InputSHA256: "read-input", StartedAt: time.Now(), ExitCode: 1, Stderr: "old UTF-8 read error",
			}); err != nil {
				t.Fatal(err)
			}
			item.ExecutionReceipt = &ExecutionReceipt{
				TaskID: item.ID, Attempt: 1,
				RepairProvenance: &RepairProvenance{
					Attempted: true, Success: test.repairSuccess, FailureReason: test.reason,
					History: []RepairAttemptProvenance{
						{Attempt: 1, FailureReason: RepairFailureInvalidSchema, Error: "older schema rejection"},
						{Attempt: 2, FailureReason: test.reason, Error: "/record/index: got string, want null; api_token=repair-secret"},
					},
				},
			}
			if test.wantSubmission {
				item.VerifyResult = &VerificationResult{Command: "old verifier", ExitCode: 1, Stderr: "old verifier failure"}
			}
			event := c.failureEventForItem(item, test.class, ReconcileOnly, "result finalization failed", FailureFingerprint{Digest: "stable-fingerprint"}, item.ID)
			if test.wantSubmission {
				if event.Command != submitResultToolName || event.Phase != "protocol" || event.FailureType != "validation" || event.ExitCode != nil || event.ReceiptID != "" || event.FailedStepID != "" {
					t.Fatalf("submission rejection attributed to a historical command: %#v", event)
				}
				if !strings.Contains(event.Stderr, "/record/index: got string, want null") || !strings.Contains(event.Hint, "/record/index") {
					t.Fatalf("latest rejection missing from recovery evidence: %#v", event)
				}
				text := RenderFailureText(event)
				for _, forbidden := range []string{"old UTF-8", "older schema", "old verifier", "repair-secret"} {
					if strings.Contains(text, forbidden) {
						t.Fatalf("failure projection contains %q: %s", forbidden, text)
					}
				}
			} else if event.Command != "view" || event.ReceiptID != "read-rejection" {
				t.Fatalf("unrelated failure lost its original causal evidence: %#v", event)
			}
			if event.Fingerprint != "stable-fingerprint" {
				t.Fatalf("diagnostic changed the stable failure fingerprint: %#v", event)
			}
			if original, ok := registry.FirstFailure(item.ID, 1); !ok || original.ID != "read-rejection" {
				t.Fatal("projection removed the historical execution receipt")
			}
		})
	}
}

func TestProtocolRetryContextRetainsRejectionWithoutToolInput(t *testing.T) {
	t.Parallel()
	prompt := buildRetryContext(FailureProtocol, errors.New("result finalization failed"), "", "", -1, nil,
		submitResultToolName, "", "/record/index: got string, want null; api_token=repair-secret", true, "", TaskDef{})
	if !strings.Contains(prompt, "last tool call: submit_result (exit: error") || !strings.Contains(prompt, "/record/index: got string, want null") {
		t.Fatalf("retry omitted the available schema rejection: %s", prompt)
	}
	if strings.Contains(prompt, "repair-secret") {
		t.Fatalf("retry exposed an unredacted diagnostic: %s", prompt)
	}
}
