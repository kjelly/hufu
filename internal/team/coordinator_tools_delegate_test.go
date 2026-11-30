package team

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

func newDelegateTestCoordinator(agents map[string]*agent.AgentDef) *Coordinator {
	return &Coordinator{
		session: &TeamSession{
			Config: agent.TeamConfig{Name: "test"},
			Agents: agents,
		},
	}
}

// A real run's Helper agent once tried to delegate to an agent named "exec",
// which was never a valid worker — an invented name with no enum to catch it
// at the schema level, costing a wasted round trip. The "agent" parameter
// must list the team's actual worker names so most providers steer the model
// away from names that were never valid, and reject them outright when they
// enforce the enum.
func TestRequestAgentToolInfoListsValidAgentsAsEnum(t *testing.T) {
	t.Parallel()
	c := newDelegateTestCoordinator(map[string]*agent.AgentDef{
		"coordinator": {Name: "coordinator", Role: "coordinator"},
		"deployer":    {Name: "deployer", Role: "worker"},
		"verifier":    {Name: "verifier", Role: "worker"},
		"helper":      {Name: "helper", Role: "worker"},
	})
	tool := &requestAgentTool{coordinator: c}
	info := tool.Info()

	agentParam, ok := info.Parameters["agent"].(map[string]any)
	if !ok {
		t.Fatalf("expected an 'agent' parameter, got %#v", info.Parameters["agent"])
	}
	enum, ok := agentParam["enum"].([]string)
	if !ok {
		t.Fatalf("expected the 'agent' parameter to carry an enum, got %#v", agentParam["enum"])
	}

	want := map[string]bool{"deployer": true, "verifier": true, "helper": true}
	if len(enum) != len(want) {
		t.Fatalf("enum = %v, want exactly %v", enum, want)
	}
	for _, name := range enum {
		if !want[name] {
			t.Errorf("enum contains unexpected agent %q", name)
		}
	}
	// The coordinator itself is never a valid delegation target.
	for _, name := range enum {
		if name == "coordinator" {
			t.Errorf("enum must not list the coordinator as a delegation target: %v", enum)
		}
	}
}

func TestRequestAgentToolInfoOmitsEnumWithNoWorkers(t *testing.T) {
	t.Parallel()
	c := newDelegateTestCoordinator(map[string]*agent.AgentDef{
		"coordinator": {Name: "coordinator", Role: "coordinator"},
	})
	tool := &requestAgentTool{coordinator: c}
	info := tool.Info()

	agentParam, ok := info.Parameters["agent"].(map[string]any)
	if !ok {
		t.Fatalf("expected an 'agent' parameter, got %#v", info.Parameters["agent"])
	}
	if _, hasEnum := agentParam["enum"]; hasEnum {
		t.Errorf("expected no enum when there are no workers, got %#v", agentParam["enum"])
	}
}

func TestRequestAgentToolUsesTypedResultWorkerSurface(t *testing.T) {
	modelID := "request-agent-worker-surface-test"
	c, def, capture := newWorkerProviderSurfaceCoordinator(t, modelID, "sub-agent")
	snapshot := setTaskInputSnapshot(t, c, false)
	testTaskCache(c).entries = make(map[string][]cachedTaskEntry)
	if err := c.startProviderExecutionBoundary(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer c.stopProviderExecutionBoundary()

	response, err := (&requestAgentTool{coordinator: c}).Run(t.Context(), fantasy.ToolCall{
		Name:  "request_agent",
		Input: `{"goal":"perform delegated work","agent":"worker"}`,
	})
	if err != nil || response.IsError {
		t.Fatalf("request_agent response=%#v err=%v", response, err)
	}

	items := c.taskTracker.TodoList().Items()
	if len(items) != 1 {
		t.Fatalf("nested task items=%#v, want one task", items)
	}
	item := items[0]
	if item.RunInputSnapshotID != snapshot.ID || item.RunInputSnapshotHash != snapshot.SnapshotHash {
		t.Fatalf("nested task lost invocation inputs: %+v", item)
	}
	if receipt := latestSuccessfulExecutionReceipt(item, c.executionRunID); receipt == nil || receipt.RunInputSnapshotID != snapshot.ID || receipt.RunInputSnapshotHash != snapshot.SnapshotHash {
		t.Fatalf("nested task has no input-bound transcript receipt: %+v", item.ExecutionReceipt)
	} else if err := c.validateResumeTranscript(t.Context(), receipt); err != nil {
		t.Fatalf("nested transcript provenance: %v", err)
	}
	if item.Agent != def.Name || item.Source != TaskSourceSubagent || !item.Execution.RequiresResult {
		t.Fatalf("nested task=%#v, want selected worker, subagent source, and required result", item)
	}
	if item.Status != TaskDone {
		t.Fatalf("nested task status=%s, want %s", item.Status, TaskDone)
	}
	result := c.GetTaskResult(item.ID)
	if result == nil || result.Status != TaskResultStatusSuccess || result.Summary != "direct provider result" {
		t.Fatalf("nested typed result=%#v, want submitted success", result)
	}
	if !strings.Contains(response.Content, result.Summary) {
		t.Fatalf("request_agent response=%q does not contain typed result summary %q", response.Content, result.Summary)
	}

	requests := capture.providerRequests()
	assertWorkerProviderRequiredContext(t, capture, "perform delegated work")
	if len(requests) == 0 {
		t.Fatal("nested worker made no provider request")
	}
	resolved, err := c.ToolResolver().ResolveTaskTools(t.Context(), def, WorkerToolResolutionRequest{
		Task: taskDefFromTodoItem(item), TodoID: item.ID, Mode: WorkerToolResolutionNormal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(requests[0], resolved.Names) {
		t.Fatalf("nested provider tools=%v, want=%v", requests[0], resolved.Names)
	}
	for _, forbidden := range []string{"agent", "finish", "request_agent", "approve_plan"} {
		if slices.Contains(requests[0], forbidden) {
			t.Fatalf("nested provider tools=%v contains coordinator-only tool %q", requests[0], forbidden)
		}
	}
}

func TestRequestAgentToolKeepsLoopInvocationsInChildReceipt(t *testing.T) {
	c, _, _ := newWorkerProviderSurfaceCoordinator(t, "inline-tool-loop-test", "sub-agent")
	setTaskInputSnapshot(t, c, false)
	testTaskCache(c).entries = make(map[string][]cachedTaskEntry)
	if err := c.startProviderExecutionBoundary(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.stopProviderExecutionBoundary(); err != nil {
			t.Error(err)
		}
	})

	const logicalTool = "source__read_document"
	const descriptor = "fixture-descriptor"
	input := gatewayCallInput(logicalTool)
	c.workerAgentOverride = scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		for i := range maxRepeatedSuccessfulToolCalls {
			id := fmt.Sprintf("call-%d", i)
			if err := call.OnToolCall(fantasy.ToolCallContent{ToolCallID: id, ToolName: dynamicToolGatewayName, Input: input}); err != nil {
				return nil, err
			}
			recordExecutedToolCall(ctx, dynamicToolGatewayName, input)
			tools.ReportToolExecutionDisposition(ctx, tools.ToolExecutionDisposition{Kind: string(ToolExecutionExecuted), Executed: true, ToolName: dynamicToolGatewayName, ToolCallID: id})
			event := DynamicToolInvocationEvent{
				Phase: "authorized", GatewayTool: dynamicToolGatewayName, LogicalTool: logicalTool, ToolCallID: id,
				DescriptorSHA256: descriptor,
			}
			reportDynamicToolInvocation(ctx, event, input, "")
			event.Phase = "finished"
			reportDynamicToolInvocation(ctx, event, "", "report content")
			result := fantasy.ToolResultOutputContentText{Text: "report content"}
			if err := call.OnToolResult(fantasy.ToolResultContent{ToolCallID: id, ToolName: dynamicToolGatewayName, Result: result}); err != nil {
				return nil, err
			}
		}
		return nil, call.OnToolCall(fantasy.ToolCallContent{ToolCallID: "trigger", ToolName: dynamicToolGatewayName, Input: input})
	}})

	parentInvocations := newDynamicInvocationAccumulator(agent.DefaultMaxSteps)
	parentDispositions := &attemptToolDispositions{}
	parentCalls := &executedToolCallRecorder{}
	parentEvidence := &toolCallEvidence{toolName: "parent", resultText: "parent output"}
	ctx := withDynamicToolInvocationSink(t.Context(), parentInvocations, nil)
	ctx = withExecutedToolCallRecorder(ctx, parentCalls)
	ctx = context.WithValue(ctx, toolCallEvidenceKey{}, parentEvidence)
	ctx = context.WithValue(ctx, tools.ToolExecutionDispositionReporterKey, newToolDispositionReporter(parentDispositions, SideEffectNone, "run", "parent", 1))
	response, err := (&requestAgentTool{coordinator: c}).Run(ctx, fantasy.ToolCall{
		Name: "request_agent", Input: `{"goal":"read the report","agent":"worker"}`,
	})
	if err != nil || !response.IsError {
		t.Fatalf("request_agent response=%#v err=%v", response, err)
	}
	if receipts, _ := parentInvocations.snapshot(); len(receipts) != 0 {
		t.Fatalf("child invocations leaked into parent: %#v", receipts)
	}
	if len(parentDispositions.snapshot()) != 0 || len(parentCalls.snapshot()) != 0 ||
		parentEvidence.toolName != "parent" || parentEvidence.resultText != "parent output" {
		t.Fatal("child contaminated the parent's gate, execution, or retry evidence")
	}
	items := c.taskTracker.TodoList().Items()
	if len(items) != 1 || items[0].Status != TaskError || items[0].ExecutionReceipt == nil {
		t.Fatalf("want one failed child with a receipt, got %#v", items)
	}
	receipt := items[0].ExecutionReceipt
	if len(receipt.ToolDispositions) != maxRepeatedSuccessfulToolCalls || receipt.ToolSequence == nil ||
		!slices.Equal(receipt.ToolSequence.Tools, []string{dynamicToolGatewayName, dynamicToolGatewayName, dynamicToolGatewayName}) {
		t.Fatalf("child receipt lost tool dispositions or sequence: %#v", receipt)
	}
	for _, disposition := range receipt.ToolDispositions {
		if disposition.TodoID != receipt.TaskID || disposition.Attempt != receipt.Attempt || disposition.RunID != receipt.RunID {
			t.Fatalf("child disposition bound to wrong attempt: %#v", disposition)
		}
	}
	store, err := OpenFileArtifactStoreReadOnly(c.artifactStoreRootPath(), c.artifactStoreRootPath())
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := store.Open(t.Context(), receipt.TranscriptRef)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transcript.Close() }()
	content, err := io.ReadAll(transcript)
	if err != nil || !strings.Contains(string(content), `"event":"tool_call","tool_call_id":"call-0","tool":"source__read_document"`) ||
		!strings.Contains(string(content), `"event":"tool_result","tool_call_id":"call-0","tool":"source__read_document"`) {
		t.Fatalf("child logical transcript missing call/result: %s, error=%v", content, err)
	}
	loop := receipt.ToolLoop
	if len(receipt.ToolInvocations) != maxRepeatedSuccessfulToolCalls || loop == nil || loop.Reason != "repeated_success" ||
		loop.TriggerCallID != "trigger" || len(loop.Results) != maxRepeatedSuccessfulToolCalls || loop.ResultsOmitted != 0 {
		t.Fatalf("inline tool loop evidence = %#v, invocations = %#v, response = %s", loop, receipt.ToolInvocations, response.Content)
	}
	for i, outcome := range loop.Results {
		if outcome.CallID != fmt.Sprintf("call-%d", i) || outcome.LogicalTool != logicalTool ||
			outcome.DescriptorSHA256 != descriptor {
			t.Fatalf("incorrect inline loop outcome: %#v", outcome)
		}
	}
	events, err := c.EventJournal().ReadEvents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	replayed := todoItemByID(ReduceToTodoList(events), items[0].ID)
	if replayed == nil || replayed.ExecutionReceipt == nil || replayed.ExecutionReceipt.ToolLoop == nil ||
		!slices.Equal(replayed.ExecutionReceipt.ToolLoop.Results, loop.Results) {
		t.Fatalf("inline replay lost the tool loop outcomes: %#v", replayed)
	}
}

func TestExecuteSubAgentFailsClosedWithoutCanonicalTodo(t *testing.T) {
	t.Parallel()
	c := newDelegateTestCoordinator(map[string]*agent.AgentDef{
		"worker": {Name: "worker", Role: "worker"},
	})
	c.taskTracker = NewTaskTracker()

	if _, err := c.ExecuteSubAgent(context.Background(), "worker", "goal", ""); err == nil || !strings.Contains(err.Error(), "Todo ID is required") {
		t.Fatalf("missing Todo ID error=%v, want fail-closed identity error", err)
	}
	invalidTodo := context.WithValue(context.Background(), todoIDKey{}, "missing")
	if _, err := c.ExecuteSubAgent(invalidTodo, "worker", "goal", ""); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("invalid Todo ID error=%v, want canonical Todo error", err)
	}
}
