package team

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

func toolEvidenceRepairFixture(t *testing.T) (*Coordinator, string, TaskDef) {
	t.Helper()
	c := newTestCoordinator(t, withMaxRetries(1))
	c.session.Agents["worker"].SideEffect = string(SideEffectNone)
	dir := t.TempDir()
	schema := strings.ReplaceAll(evidenceTestSchema, `"tool":"read_document"`, `"tool":"view"`)
	schema = strings.ReplaceAll(schema, `"input_pointer":"/key"`, `"input_pointer":"/file_path"`)
	writeResultContractSchema(t, dir, "evidence.json", schema)
	compiled, err := compileResultContractSchema(dir, "evidence.json")
	if err != nil {
		t.Fatal(err)
	}
	c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	ref := compiled.ref(true)
	items := c.taskTracker.TodoList().AddBatch([]TodoSpec{{Agent: "worker", Desc: "read the document", SideEffect: SideEffectNone,
		ResultContract: &ref, Execution: ExecutionContract{RequiresResult: true}}})
	task := taskDefFromTodoItem(items[0])
	return c, items[0].ID, task
}

func observedDocumentTurn(t *testing.T) scriptedTurn {
	t.Helper()
	return scriptedTurn{stream: func(_ context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		observation := fantasy.ToolCallContent{ToolCallID: "original-read", ToolName: "view", Input: `{"file_path":"document-a"}`}
		result := fantasy.ToolResultContent{ToolCallID: observation.ToolCallID, ToolName: observation.ToolName,
			Result: fantasy.ToolResultOutputContentText{Text: `{"text":"` + strings.Repeat("navigation ", maxRepairObservationRunes/10+1) + `the exact words in a document"}`}}
		if err := call.OnToolCall(observation); err != nil {
			return nil, err
		}
		if err := call.OnToolResult(result); err != nil {
			return nil, err
		}
		return &fantasy.AgentResult{
			Steps:    []fantasy.StepResult{{Response: fantasy.Response{Content: fantasy.ResponseContent{observation, result}}}},
			Response: fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: "Ready to submit the report."}}},
		}, nil
	}}
}

func submitEvidenceRepairTurn(t *testing.T, c *Coordinator, id string) scriptedTurn {
	t.Helper()
	return scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if recorder, _ := ctx.Value(taskTranscriptKey{}).(*taskTranscript); recorder != nil {
			t.Fatal("result repair can append to the original transcript")
		}
		toolCall := submitResultCall("repair-submit", `{"status":"success","summary":"Document checked","structured_payload":`+evidenceTestPayload+`}`)
		if err := call.OnToolCall(toolCall); err != nil {
			return nil, err
		}
		response, err := (&submitResultTool{coordinator: c, todoID: id}).Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: toolCall.Input})
		if err != nil || response.IsError {
			t.Fatalf("submit_result: response=%#v error=%v", response, err)
		}
		result := submitResultOutcome(toolCall.ToolCallID, "")
		if err := call.OnToolResult(result); err != nil {
			return nil, err
		}
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{{Response: fantasy.Response{Content: fantasy.ResponseContent{toolCall, result}}}}}, nil
	}}
}

func TestProtocolRepairPreservesToolEvidence(t *testing.T) {
	t.Parallel()
	for _, initialFailure := range []string{"none", "schema", "preparation", "exhausted", "no_tool_call", "no_tool_call_exhausted", "empty_output", "empty_output_exhausted"} {
		t.Run(initialFailure, func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			workerTurn := observedDocumentTurn(t)
			if strings.HasPrefix(initialFailure, "empty_output") {
				observe := workerTurn.stream
				workerTurn.stream = func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
					result, err := observe(ctx, call)
					if result != nil {
						result.Response.Content = nil
					}
					return result, err
				}
			}
			worker := scriptWorker(workerTurn)
			c.workerAgentOverride = worker
			turn := submitEvidenceRepairTurn(t, c, id)
			var repair *scriptedWorker
			switch initialFailure {
			case "schema":
				repair = scriptWorker(scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
					return &fantasy.AgentResult{Steps: invalidSchemaRepairSteps()}, nil
				}}, turn)
			case "preparation":
				repair = scriptWorker(scriptedTurn{err: errors.New("repair stream failed")}, turn)
			case "exhausted":
				repair = scriptWorker(scriptedTurn{err: errors.New("repair stream failed")})
			case "no_tool_call", "empty_output":
				repair = scriptWorker(textTurn("The report is ready."), turn)
			case "no_tool_call_exhausted", "empty_output_exhausted":
				repair = scriptWorker(textTurn("The report is ready."))
			default:
				repair = scriptWorker(turn)
			}
			c.repairAgentOverride = repair
			ctx := context.WithValue(withTestProtocolRepairInvocationContext(t.Context()), taskTranscriptKey{}, &taskTranscript{todoID: "parent-task"})
			_, err := c.executeTask(ctx, task, id)
			if worker.Calls() != 1 {
				t.Fatalf("worker was replayed %d times", worker.Calls())
			}
			if !strings.Contains(repair.Prompt(t, 1), "the exact words in a document") {
				t.Fatal("repair saw only the navigation prefix instead of the source quote")
			}
			if strings.HasSuffix(initialFailure, "exhausted") {
				item := todoByID(t, c, id)
				if err == nil || item.Status != TaskBlocked || repair.Calls() != 2 || item.ExecutionReceipt.TranscriptRef == "" {
					t.Fatalf("exhaustion lost its recovery boundary: task=%#v calls=%d error=%v", item, repair.Calls(), err)
				}
				if item.FailureEvent == nil || item.FailureEvent.RetryDisposition != ReconcileOnly {
					t.Fatal("exhausted result repair did not require reconciliation")
				}
				if item.TypedResult == nil || item.TypedResult.Status != TaskResultStatusPartial || item.TypedResult.RawOutputRef == nil || strings.Contains(item.TypedResult.Summary, "no usable execution evidence") {
					t.Fatal("exhausted repair discarded observed evidence because the final text was empty")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			item := todoByID(t, c, id)
			payload := item.TypedResult.StructuredPayload
			if item.Status != TaskDone || payload == nil || payload.EvidenceDowngrades != 0 || !bytes.Contains(payload.Value, []byte(`"call_id":"original-read"`)) {
				t.Fatalf("repair lost the original tool evidence: %#v", item.TypedResult)
			}
			if item.ExecutionReceipt.Attempt != 1 || len(item.ExecutionReceipts) != 1 || item.ExecutionReceipt.ResultPayloadSHA256 != payload.SHA256 || item.ExecutionReceipt.ResultValidation != ResultValidationValid {
				t.Fatal("result repair created a new execution occurrence")
			}
			original := readStoredArtifact(t, c.session.Workspace, item.ExecutionReceipt.TranscriptRef)
			if bytes.Contains(original, []byte("repair-submit")) || !bytes.Contains(original, []byte("original-read")) {
				t.Fatal("repair rewrote the original execution evidence")
			}
			// Serialize through the same canonical projections persisted by the
			// event store; the receipt and full result must retain their bindings.
			data, err := json.Marshal(taskTransitionPayload(item))
			if err != nil {
				t.Fatal(err)
			}
			replayed := ReduceToTodoList([]RunEvent{{Type: string(EventTaskCreated), TaskID: item.ID, Payload: data}})
			if len(replayed) != 1 {
				t.Fatal("task replay lost the repaired occurrence")
			}
			restored := replayed[0]
			evidence, err := c.restoreProtocolRepairToolEvidence(t.Context(), restored)
			if err != nil || len(evidence.evidenceRecords()) == 0 || restored.TypedResult.StructuredPayload.SHA256 != payload.SHA256 {
				t.Fatalf("persisted repair lost evidence: error=%v", err)
			}
		})
	}
}

func interruptedToolEvidenceFixture(t *testing.T, c *Coordinator, id string, task TaskDef, attempt int) *TodoItem {
	t.Helper()
	transcript, err := newTaskTranscriptForAttempt(c.session.Workspace, id, c.executionRunID, attempt, "worker")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transcript.Close() })
	if err := transcript.RecordToolCall("original-read", "view", `{"file_path":"document-a"}`); err != nil {
		t.Fatal(err)
	}
	if err := transcript.RecordToolResult("original-read", "view", `{"text":"`+strings.Repeat("navigation ", maxRepairObservationRunes/10+1)+`the exact words in a document"}`, false); err != nil {
		t.Fatal(err)
	}
	ref, err := sealVerbatimTaskTranscript(transcript)
	if err != nil {
		t.Fatal(err)
	}
	receipt := &ExecutionReceipt{RunID: c.executionRunID, TaskID: id, Attempt: attempt, ProducerID: "worker", TranscriptRef: ref.ID,
		ResultContractID: task.ResultContract.ID, ResultContractSHA256: task.ResultContract.SchemaSHA256}
	if err := c.setAttemptReceipt(id, receipt); err != nil {
		t.Fatal(err)
	}
	if err := c.commitTaskTransitionFromCurrent(t.Context(), id, TaskProtocolIncomplete, "missing result", "Ready to submit the report.", nil); err != nil {
		t.Fatal(err)
	}
	return todoByID(t, c, id)
}

func TestResumedProtocolRepairPreservesToolEvidence(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name       string
		attempt    int
		empty      bool
		prior      RepairFailureReason
		firstFails bool
	}{
		{name: "first attempt", attempt: 1},
		{name: "later attempt", attempt: 3},
		{name: "empty output", attempt: 1, empty: true},
		{name: "prior missing call", attempt: 3, empty: true, prior: RepairFailureNoToolCall},
		{name: "missing call retry", attempt: 3, firstFails: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			item := interruptedToolEvidenceFixture(t, c, id, task, scenario.attempt)
			if scenario.empty {
				if err := c.commitTaskTransitionFromCurrent(t.Context(), id, TaskProtocolIncomplete, "missing result", "", nil); err != nil {
					t.Fatal(err)
				}
				item = todoByID(t, c, id)
			}
			if scenario.prior != "" {
				receipt := cloneExecutionReceipt(item.ExecutionReceipt)
				receipt.RepairProvenance = &RepairProvenance{Attempted: true, RepairAttempts: 1, FailureReason: scenario.prior,
					History: []RepairAttemptProvenance{{Attempt: 1, FailureReason: scenario.prior}}}
				if err := c.setAttemptReceipt(id, &receipt); err != nil {
					t.Fatal(err)
				}
				item = todoByID(t, c, id)
			}
			before := readStoredArtifact(t, c.session.Workspace, item.ExecutionReceipt.TranscriptRef)
			worker := scriptWorker(textTurn("worker must not run"))
			c.workerAgentOverride = worker
			turns := []scriptedTurn{submitEvidenceRepairTurn(t, c, id)}
			if scenario.firstFails {
				turns = append([]scriptedTurn{textTurn("Ready to submit.")}, turns...)
			}
			repair := scriptWorker(turns...)
			c.repairAgentOverride = repair
			if _, err := c.resumeProtocolIncompleteTask(withTestProtocolRepairInvocationContext(t.Context()), task, item); err != nil {
				t.Fatal(err)
			}
			item = todoByID(t, c, id)
			if worker.Calls() != 0 || repair.Calls() != len(turns) || item.Status != TaskDone || item.TypedResult.StructuredPayload.EvidenceDowngrades != 0 {
				t.Fatalf("resumed repair lost evidence: %#v", item)
			}
			if !strings.Contains(repair.Prompt(t, 1), "the exact words in a document") || item.ExecutionReceipt.Attempt != scenario.attempt || item.ExecutionReceipt.ResultValidation != ResultValidationValid || item.ExecutionReceipt.ResultPayloadSHA256 != item.TypedResult.StructuredPayload.SHA256 {
				t.Fatal("resumed repair lost original facts or attempt identity")
			}
			after := readStoredArtifact(t, c.session.Workspace, item.ExecutionReceipt.TranscriptRef)
			if !bytes.Equal(before, after) {
				t.Fatal("resumed repair modified the original transcript")
			}
		})
	}
}

func TestProtocolRepairRejectsUnboundToolEvidence(t *testing.T) {
	t.Parallel()
	for _, mismatch := range []string{"run", "task", "agent", "snapshot", "schema", "scope", "missing", "tampered"} {
		t.Run(mismatch, func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			item := interruptedToolEvidenceFixture(t, c, id, task, 1)
			switch mismatch {
			case "run":
				item.ExecutionReceipt.RunID = "other-run"
			case "task":
				item.ExecutionReceipt.TaskID = "other-task"
			case "agent":
				item.ExecutionReceipt.ProducerID = "other-worker"
			case "snapshot":
				item.ExecutionReceipt.RunInputSnapshotHash = "other-snapshot"
			case "schema":
				item.ExecutionReceipt.ResultContractSHA256 = "other-schema"
			case "scope":
				item.ExecutionReceipt.ArtifactScope = &ArtifactAccessScope{RunID: c.executionRunID, TaskID: id, Attempt: 2}
			case "missing":
				item.ExecutionReceipt.TranscriptRef = "sha256-" + strings.Repeat("0", 64)
			case "tampered":
				store, err := OpenFileArtifactStoreReadOnly(c.session.Workspace, c.session.Workspace)
				if err != nil {
					t.Fatal(err)
				}
				ref, err := store.Get(t.Context(), item.ExecutionReceipt.TranscriptRef)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(store.root, "data", ref.ID), []byte("forged transcript"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if evidence, err := c.restoreProtocolRepairToolEvidence(t.Context(), item); err == nil || evidence != nil {
				t.Fatalf("admitted %s evidence: %#v error=%v", mismatch, evidence, err)
			}
			repair := scriptWorker(textTurn("must not run"))
			c.repairAgentOverride = repair
			if _, err := c.resumeProtocolIncompleteTask(withTestProtocolRepairInvocationContext(t.Context()), task, item); err == nil || repair.Calls() != 0 || todoByID(t, c, id).Status != TaskBlocked {
				t.Fatalf("unbound evidence reached a repair model: calls=%d error=%v", repair.Calls(), err)
			}
		})
	}
}

func TestSubmissionRepairEvidenceScope(t *testing.T) {
	t.Parallel()
	for _, mismatch := range []string{"none", "run", "task", "agent", "attempt", "ordinary_submission"} {
		t.Run(mismatch, func(t *testing.T) {
			c, id, _ := toolEvidenceRepairFixture(t)
			ctx := occurrenceTestContext(c, id, 1)
			transcript := &taskTranscript{todoID: id, runID: c.executionRunID, agent: "worker", attempt: 1, evidence: evidenceTestRecords()}
			switch mismatch {
			case "run":
				transcript.runID = "other-run"
			case "task":
				transcript.todoID = "other-task"
			case "agent":
				transcript.agent = "other-agent"
			case "attempt":
				transcript.attempt = 2
			}
			ctx = context.WithValue(ctx, protocolRepairToolEvidenceKey{}, transcript)
			ctx = context.WithValue(ctx, protocolRepairExecutionKey{}, mismatch != "ordinary_submission")
			records, err := submissionToolEvidence(ctx, c, id)
			if err != nil || (len(records) > 0) != (mismatch == "none") {
				t.Fatalf("scope %s: records=%d error=%v", mismatch, len(records), err)
			}
		})
	}
}

func TestRequiredArtifactReadHandoffAfterDuplicateActiveToolID(t *testing.T) {
	t.Parallel()
	const page = "The complete assigned source page"
	c, producer, _, receipt := resultCollectionIdentityFixture(t, "http://127.0.0.1:1/v1", false, "", nil, func(c *Coordinator, spec *TodoSpec, _ []string) {
		if err := c.resolveRunInputsForInvocation(t.Context(), "review the assigned source page"); err != nil {
			t.Fatal(err)
		}
		snapshot := c.RunInputSnapshot()
		spec.RunInputSnapshotID, spec.RunInputSnapshotHash = snapshot.ID, snapshot.SnapshotHash
	}, func(c *Coordinator) {
		worker := c.session.Agents["worker"]
		worker.Tools = "view"
		worker.ResultTransport = agent.ResultTransportTool
		worker.Generation.ContextWindow = 32_768
		c.session.Agents["coordinator"] = &agent.AgentDef{Name: "coordinator", Role: "coordinator", Generation: worker.Generation}
		c.session.Scope = WorkspaceScope{Managed: true, ControlRoot: c.session.Workspace, SubjectRoot: c.projectDir}
		c.coreTools = []fantasy.AgentTool{tools.NewViewTool(tools.WithArtifactOpener(c.openArtifactRef))}
	})
	c.providerBoundaryStart = func(context.Context, string) error { return nil }
	c.delegatedTasks = make(map[string]int)
	store, err := NewFileArtifactStore(c.session.Workspace, c.projectDir)
	if err != nil {
		t.Fatal(err)
	}
	source, err := store.Put(t.Context(), PutArtifactRequest{
		Kind: "source", Path: "source.txt", Content: []byte(page),
		RunID: c.executionRunID, TaskID: producer.ID, Attempt: 1, Agent: producer.Agent,
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared := &TaskResult{TaskID: producer.ID, Attempt: 1, Agent: producer.Agent, Status: TaskResultStatusSuccess,
		Summary: "prepared the assigned page", Source: "runtime", Artifacts: []ArtifactRef{source.ArtifactRef}}
	if err := c.taskTracker.TodoList().SetTypedResult(producer.ID, prepared); err != nil {
		t.Fatal(err)
	}
	if err := c.setAttemptReceipt(producer.ID, &receipt); err != nil {
		t.Fatal(err)
	}
	if err := c.CommitTaskTransition(t.Context(), producer.ID, TaskInProgress, TaskDone, "prepared", "", nil); err != nil {
		t.Fatal(err)
	}
	manifest := WorksetManifest{SchemaVersion: WorksetSchemaVersion, Items: []WorksetItem{{
		Key: "one", Bindings: map[string]string{"name": "one"}, Inputs: []ArtifactRef{source.ArtifactRef},
		RequiredReads: []tools.ArtifactReadCoverage{{
			ArtifactID: source.ID, SHA256: source.SHA256, ByteSize: source.ByteSize,
			Ranges: []tools.ArtifactByteRange{{Start: 0, End: source.ByteSize}},
		}},
	}}}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeWorksetManifest(t, c.session.Workspace, string(data))
	view := c.coreTools[0]
	input := fmt.Sprintf(`{"artifact_ref":%q,"byte_offset":0}`, source.ID)
	resultInput := `{"status":"success","summary":"Reviewed the complete source page"}`
	reads := 0
	worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		model := contextWindowTestModel{modelID: "ollama/test"}
		ctx, _, err := call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{
			Model: model, Messages: []fantasy.Message{fantasy.NewUserMessage("Read the assigned source page.")},
		})
		if err != nil {
			return nil, err
		}
		taskID, _ := ctx.Value(todoIDKey{}).(string)
		submit := &submitResultTool{coordinator: c, todoID: taskID}
		gated := c.gatePolicyTools([]fantasy.AgentTool{submit, view})
		premature := submitResultCall("shared", resultInput)
		read := fantasy.ToolCallContent{ToolCallID: "shared", ToolName: view.Info().Name, Input: input}
		assistant := fantasy.Message{Role: fantasy.MessageRoleAssistant}
		tool := fantasy.Message{Role: fantasy.MessageRoleTool}
		var contents fantasy.ResponseContent
		for _, tc := range []fantasy.ToolCallContent{premature, read} {
			if err := call.OnToolCall(tc); err != nil {
				return nil, err
			}
			assistant.Content = append(assistant.Content, fantasy.ToolCallPart{
				ToolCallID: tc.ToolCallID, ToolName: tc.ToolName, Input: tc.Input,
			})
			contents = append(contents, tc)
		}
		for i, tc := range []fantasy.ToolCallContent{premature, read} {
			response, err := gated[i].Run(ctx, fantasy.ToolCall{ID: tc.ToolCallID, Name: tc.ToolName, Input: tc.Input})
			if err != nil || response.IsError != (i == 0) || response.StopTurn {
				return nil, fmt.Errorf("tool %s response = %#v, error = %v", tc.ToolName, response, err)
			}
			result := submitResultOutcome(tc.ToolCallID, response.Content)
			result.ToolName = tc.ToolName
			if i == 1 {
				reads++
				result.Result = fantasy.ToolResultOutputContentText{Text: response.Content}
			}
			if err := call.OnToolResult(result); err != nil {
				return nil, err
			}
			contents = append(contents, result)
			tool.Content = append(tool.Content, fantasy.ToolResultPart{
				ToolCallID: tc.ToolCallID, Output: result.Result,
			})
		}
		messages := []fantasy.Message{fantasy.NewUserMessage("Read the assigned source page."), assistant, tool}
		_, _, err = call.PrepareStep(ctx, fantasy.PrepareStepFunctionOptions{
			Model: model, Messages: messages, StepNumber: 1,
			Steps: []fantasy.StepResult{{Messages: messages[1:], Response: fantasy.Response{Content: contents}}},
		})
		var pairing *toolPairingError
		if !errors.As(err, &pairing) || pairing.Reason != "duplicate_call_id" || pairing.PriorResult {
			return nil, fmt.Errorf("duplicate active ID admitted to provider: %v", err)
		}
		// Fantasy returns no result when preparing the next step fails.
		return nil, err
	}})
	repair := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if !strings.Contains(call.Prompt, page) {
			return nil, errors.New("repair did not receive the authenticated source page")
		}
		tc := submitResultCall("repair-submit", resultInput)
		if err := call.OnToolCall(tc); err != nil {
			return nil, err
		}
		taskID, _ := ctx.Value(todoIDKey{}).(string)
		submit := &submitResultTool{coordinator: c, todoID: taskID}
		response, err := submit.Run(ctx, fantasy.ToolCall{ID: tc.ToolCallID, Name: tc.ToolName, Input: tc.Input})
		if err != nil || response.IsError {
			return nil, fmt.Errorf("repair submission = %#v, error = %v", response, err)
		}
		result := submitResultOutcome(tc.ToolCallID, "")
		if err := call.OnToolResult(result); err != nil {
			return nil, err
		}
		return &fantasy.AgentResult{Steps: []fantasy.StepResult{{Response: fantasy.Response{Content: fantasy.ResponseContent{tc, result}}}}}, nil
	}})
	c.workerAgentOverride = worker
	c.repairAgentOverride = repair
	modelSpecs := map[string]ModelContextSpec{
		"test":        GlobalModelSpecRegistry().GetSpec("test"),
		"ollama/test": GlobalModelSpecRegistry().GetSpec("ollama/test"),
	}
	_, err = c.ExecuteTasks(withTestProtocolRepairInvocationContext(t.Context()), []TaskDef{{
		ID: "reviews", Agent: "worker", Model: "ollama/test", SideEffect: SideEffectNone,
		Execution: ExecutionContract{RequiresResult: true, SubmitAfterRequiredReads: true},
		FanOut:    &FanOutSpec{Source: "manifest.json", GoalTemplate: "Review {name}"},
	}})
	items := c.taskTracker.TodoList().Items()
	if len(items) != 2 {
		t.Fatalf("expected the producer and one worker, got %d tasks: %v", len(items), err)
	}
	final := items[1]
	if err != nil || final.Status != TaskDone || final.TypedResult == nil || final.TypedResult.Status != TaskResultStatusSuccess ||
		worker.Calls() != 1 || repair.Calls() != 1 || reads != 1 {
		t.Fatalf("status=%s detail=%s result=%+v worker=%d repair=%d reads=%d error=%v", final.Status, final.Detail, final.TypedResult, worker.Calls(), repair.Calls(), reads, err)
	}
	for id, initial := range modelSpecs {
		if current := GlobalModelSpecRegistry().GetSpec(id); current != initial {
			t.Errorf("local history rejection changed %q model context from %+v to %+v", id, initial, current)
		}
	}
}

func TestRequiredArtifactReadHandoffRestoresOriginalLease(t *testing.T) {
	c, item, ctx, receipt, view := requiredReadTaskFixture(t, "complete document", false, func(spec *TodoSpec) {
		spec.Execution.SubmitAfterRequiredReads = true
	})
	deliverRequiredRead(t, c, ctx, view, "original-read", `{"artifact_ref":"`+item.WorksetBinding.Inputs[0].ID+`"}`)
	work, err := submitResultRuntimeIdentityFromContext(ctx, c, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	receipt.ResultWorkDispatchID, receipt.ResultWorkOccurrenceRevision = work.DispatchID, work.OccurrenceRevision
	if err := c.setAttemptReceipt(item.ID, &receipt); err != nil {
		t.Fatal(err)
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, item.ID, TaskProtocolIncomplete, "missing submission", "complete work report", nil); err != nil {
		t.Fatal(err)
	}
	events, err := c.EventJournal().ReadEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	replayed := ReduceToTodoList(events)
	if len(replayed) != 1 {
		t.Fatalf("replayed %d tasks", len(replayed))
	}
	evidence, err := c.restoreProtocolRepairToolEvidence(ctx, replayed[0])
	if err != nil || evidence == nil {
		t.Fatalf("restore sealed transcript: %v", err)
	}
	c.setCurrentTaskAttempt(item.ID, 1)
	lease, ok := c.activeTaskResultOccurrence(item.ID)
	if !ok || lease.DispatchID == work.DispatchID {
		t.Fatal("repair did not acquire a fresh lease")
	}
	repair := withProtocolRepairToolEvidence(withSubmitResultRuntimeIdentity(ctx, lease), evidence)
	repair = context.WithValue(repair, protocolRepairExecutionKey{}, true)
	response, err := (&submitResultTool{coordinator: c, todoID: item.ID}).Run(repair, fantasy.ToolCall{ID: "repair-submit", Name: submitResultToolName, Input: `{"status":"success","summary":"Complete document reviewed"}`})
	if err != nil || response.IsError {
		t.Fatalf("result-only submission: %s, %v", response.Content, err)
	}
}

func TestProtocolRepairAfterTruncation(t *testing.T) {
	t.Parallel()
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%t", resumed), func(t *testing.T) {
			c, id, task := toolEvidenceRepairFixture(t)
			capped := scriptedTurn{stream: func(context.Context, fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				return &fantasy.AgentResult{Steps: []fantasy.StepResult{{Response: fantasy.Response{FinishReason: fantasy.FinishReasonLength, Usage: fantasy.Usage{OutputTokens: 16384}}}}}, nil
			}}
			repair := scriptWorker(capped, submitEvidenceRepairTurn(t, c, id))
			c.repairAgentOverride = repair
			worker := scriptWorker(observedDocumentTurn(t))
			c.workerAgentOverride = worker
			ctx := withTestProtocolRepairInvocationContext(t.Context())
			var err error
			if resumed {
				item := interruptedToolEvidenceFixture(t, c, id, task, 1)
				_, err = c.resumeProtocolIncompleteTask(ctx, task, item)
			} else {
				_, err = c.executeTask(ctx, task, id)
			}
			if err != nil {
				t.Fatal(err)
			}
			item := todoByID(t, c, id)
			if item.Status != TaskDone || repair.Calls() != 2 || worker.Calls() != map[bool]int{true: 0, false: 1}[resumed] {
				t.Fatalf("status=%v repairs=%d worker=%d", item.Status, repair.Calls(), worker.Calls())
			}
			if prompt := repair.Prompt(t, 2); !strings.Contains(prompt, "16384") || !strings.Contains(prompt, "the exact words in a document") {
				t.Fatal("retry did not use the observed output limit and original evidence")
			}
		})
	}
}

func TestRequiredArtifactReadHandoffDirectRepairGrant(t *testing.T) {
	t.Run("missing call", func(t *testing.T) { checkRequiredReadGrant(t, "", false) })
	t.Run("split submission", func(t *testing.T) { checkRequiredReadGrant(t, splitTestCall, false) })
	t.Run("redacted split submission", func(t *testing.T) {
		input := strings.Replace(splitTestCall, "keep this", "ghp_"+strings.Repeat("X", 36), 1)
		checkRequiredReadGrant(t, input, true)
	})
	t.Run("named redaction in split tail", func(t *testing.T) {
		checkRequiredReadGrant(t, strings.Replace(splitTestCall, "claim", "[REDACTED:demo]", 1), true)
	})
}

func checkRequiredReadGrant(t *testing.T, input string, redacted bool) {
	t.Helper()
	split := input != ""
	compiled, err := compileResultContractDocument("split.json", []byte(splitTestSchema))
	if err != nil {
		t.Fatal(err)
	}
	contract := compiled.ref(true)
	c, item, ctx, receipt, view := requiredReadTaskFixture(t, "complete assigned document", false, func(spec *TodoSpec) {
		spec.Execution.SubmitAfterRequiredReads = true
		spec.SideEffect = SideEffectNone
		if split {
			spec.ResultContract = &contract
		}
	})
	if split {
		c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
		receipt.ResultContractID, receipt.ResultContractSHA256 = compiled.ID, compiled.SchemaSHA256
	}
	call := fantasy.ToolCall{ID: "original-read", Name: view.Info().Name, Input: fmt.Sprintf(`{"artifact_ref":%q}`, item.WorksetBinding.Inputs[0].ID)}
	response, err := view.Run(ctx, call)
	if err != nil || response.IsError {
		t.Fatalf("read: %v %s", err, response.Content)
	}
	if err := c.captureRequiredArtifactRead(ctx, view, call, response, ""); err != nil {
		t.Fatal(err)
	}
	work, err := submitResultRuntimeIdentityFromContext(ctx, c, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	receipt.ResultWorkDispatchID, receipt.ResultWorkOccurrenceRevision = work.DispatchID, work.OccurrenceRevision
	receipt.RepairProvenance = &RepairProvenance{Attempted: true, RepairAttempts: 2, FailureReason: RepairFailureNoToolCall}
	item.ContextManifests = []ContextInjectionManifest{{RunID: receipt.RunID, TaskID: item.ID, Attempt: 1, Agent: item.Agent, ModelCalled: true, ModelExecutionID: receipt.ModelExecutionID, Trigger: ContextTriggerTaskDispatch, Purpose: contextPurposeForTrigger(ContextTriggerTaskDispatch)}}
	if err := c.taskTracker.TodoList().SetContextManifest(item.ID, &item.ContextManifests[0]); err != nil {
		t.Fatal(err)
	}
	if err := c.setAttemptReceipt(item.ID, &receipt); err != nil {
		t.Fatal(err)
	}
	item = todoByID(t, c, item.ID)
	if _, err := c.directRepairGrant(ctx, item); err == nil {
		t.Fatal("accepted transcript without the required read")
	}
	transcript, err := newTaskTranscriptForAttempt(c.session.Workspace, item.ID, receipt.RunID, 1, item.Agent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transcript.Close() })
	if err := errors.Join(transcript.RecordToolCall(call.ID, call.Name, call.Input), transcript.RecordToolResult(call.ID, call.Name, response.Content, false)); err != nil {
		t.Fatal(err)
	}
	if split {
		if err := errors.Join(transcript.RecordToolCall("split", submitResultToolName, input), transcript.recordToolResult("split", submitResultToolName, nonObjectRuntimePayload, true, RepairFailureSource)); err != nil {
			t.Fatal(err)
		}
		receipt.WorkSubmissionFailure = RepairFailureSource
		receipt.RepairProvenance = &RepairProvenance{FailureReason: RepairFailureSource, Error: nonObjectRuntimePayload, SubmissionReceiptID: submissionToolReceiptID(item.ID, 1, 0, 1, "split")}
	}
	ref, err := sealVerbatimTaskTranscript(transcript)
	if err != nil {
		t.Fatal(err)
	}
	receipt.TranscriptRef = ref.ID
	if err := c.setAttemptReceipt(item.ID, &receipt); err != nil {
		t.Fatal(err)
	}
	if split {
		item = todoByID(t, c, item.ID)
		item.Status = TaskBlocked
		item.FailureEvent = &FailureEventPayload{TaskID: item.ID, FailureClass: FailureProtocol, ReceiptID: receipt.RepairProvenance.SubmissionReceiptID}
		c.taskTracker.TodoList().Restore([]*TodoItem{item})
		grant, err := c.directRepairGrant(ctx, item)
		if redacted {
			if grant != nil || !errors.Is(err, errResultCandidateRedaction) {
				t.Fatalf("redacted submission grant = %+v, err = %v", grant, err)
			}
			return
		}
		if err != nil || grant.AdditionalAttempts != 0 {
			t.Fatalf("local grant: %+v %v", grant, err)
		}
		forged := *grant
		forged.AdditionalAttempts = 2
		if c.validateResultRepairGrant(ctx, item, TaskProtocolIncomplete, &forged) == nil {
			t.Fatal("granted extra model calls")
		}
		forged = *grant
		forged.SplitPayloadSHA256 = "tampered"
		if c.validateResultRepairGrant(ctx, item, TaskProtocolIncomplete, &forged) == nil {
			t.Fatal("accepted substituted arguments")
		}
		if err := c.CommitTaskTransition(ctx, item.ID, TaskBlocked, TaskProtocolIncomplete, "local repair", "", map[string]any{"result_repair_grant": grant}); err != nil {
			t.Fatal(err)
		}
		restored := todoByID(t, c, item.ID)
		if !pendingSplitSubmission(restored) {
			t.Fatal("missing local continuation")
		}
		if validateResultRepairTarget(restored) == nil {
			t.Fatal("granted twice")
		}
		data, err := json.Marshal(restored, collectionDurationFormat)
		if err != nil {
			t.Fatal(err)
		}
		var replayed TodoItem
		if err := json.Unmarshal(data, &replayed, collectionDurationFormat); err != nil {
			t.Fatal(err)
		}
		c.taskTracker.TodoList().Restore([]*TodoItem{&replayed})
		if _, err := c.resumeProtocolIncompleteResult(t.Context(), taskDefFromTodoItem(&replayed), &replayed); err != nil {
			t.Fatal(err)
		}
		done := todoByID(t, c, item.ID)
		if done.Status != TaskDone || done.ExecutionReceipt.TranscriptRef != ref.ID || done.ExecutionReceipt.RepairProvenance.RepairAttempts != 0 || !done.ExecutionReceipt.RepairProvenance.Success {
			t.Fatalf("local repair: %s %+v", done.Status, done.ExecutionReceipt.RepairProvenance)
		}
		assertSplitResult(t, done.TypedResult)
		return
	}
	grant, err := c.directRepairGrant(ctx, todoByID(t, c, item.ID))
	if err != nil || grant.AdditionalAttempts != 2 || grant.TranscriptRef != ref.ID {
		t.Fatalf("required read grant: %+v %v", grant, err)
	}
}

func TestProtocolRepairBudgetAdmission(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		for _, remaining := range []int64{38665, 51031} {
			t.Run(fmt.Sprintf("resumed=%t/remaining=%d", resumed, remaining), func(t *testing.T) {
				c, id, task := toolEvidenceRepairFixture(t)
				worker := scriptWorker(observedDocumentTurn(t))
				c.workerAgentOverride = worker
				ctx := withTestProtocolRepairInvocationContext(t.Context())
				var interrupted *TodoItem
				if resumed {
					interrupted = interruptedToolEvidenceFixture(t, c, id, task, 1)
				}
				const limit, request = 2_000_000, 51_031
				c.SetBudget(0, limit)
				used := limit - remaining
				// The fresh scripted observation settles one input token.
				before := used
				if !resumed {
					before--
				}
				c.tokenBudgetRoot().addTokens(before)
				submit := submitEvidenceRepairTurn(t, c, id)
				sends := 0
				repair := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
					reservation, err := c.reserveTokenStepFor(ctx, request)
					if err != nil {
						return nil, fmt.Errorf("prepare result: %w", err)
					}
					sends++
					defer c.releaseTokenStep(&reservation)
					result, err := submit.stream(ctx, call)
					result.Steps[0].Usage.TotalTokens = 13000
					return result, err
				}})
				c.repairAgentOverride = repair
				var err error
				if resumed {
					_, err = c.resumeProtocolIncompleteTask(ctx, task, interrupted)
				} else {
					_, err = c.executeTask(ctx, task, id)
				}
				item := todoByID(t, c, id)
				if repair.Calls() != 1 || worker.Calls() != map[bool]int{true: 0, false: 1}[resumed] || c.Budget().Reserved() != 0 {
					t.Fatalf("preparations=%d worker=%d reserved=%d err=%v", repair.Calls(), worker.Calls(), c.Budget().Reserved(), err)
				}
				proof := item.ExecutionReceipt.RepairProvenance
				if proof == nil || len(proof.History) != 1 || item.ExecutionReceipt.TranscriptRef == "" {
					t.Fatalf("missing original work or repair history: %+v", proof)
				}
				if remaining < request {
					if err == nil || item.Status != TaskBlocked || proof.Success || proof.FailureReason != repairFailurePreparation || !strings.Contains(proof.Error, "51031") || sends != 0 || c.TokensUsed() != used {
						t.Fatalf("refusal: status=%s sends=%d used=%d error=%v reason=%s detail=%s", item.Status, sends, c.TokensUsed(), err, proof.FailureReason, proof.Error)
					}
				} else if err != nil || item.Status != TaskDone || !proof.Success || sends != 1 || c.TokensUsed() != used+13000 {
					t.Fatalf("exact fit: status=%s sends=%d used=%d error=%v", item.Status, sends, c.TokensUsed(), err)
				}
			})
		}
	}
}
