package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/utils"
)

func TestResultCollectionPreservesWorkAfterToolLoop(t *testing.T) {
	for _, scenario := range []string{"collected", "successful_loop", "redacted_gateway", "repair", "invalid", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			var collections atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 131072","model_info":{"general.architecture":"qwen2","qwen2.context_length":131072},"capabilities":["completion","tools"]}`)
					return
				}
				var request map[string]any
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Error(err)
					return
				}
				assertCollectorResponseChannel(t, request)
				if messages := fmt.Sprint(request["messages"]); !strings.Contains(messages, "Work stopped by loop protection") || !strings.Contains(messages, "retained observation") {
					t.Error("collector lost the work stop or original evidence")
				}
				n := collections.Add(1)
				body := `{"status":"completed_with_gaps","summary":"retained observation; repeated source access stopped"}`
				if scenario == "invalid" {
					body = `{"status":`
				} else if scenario == "repair" && n == 1 {
					body = `{"status":"success","summary":"must reject unqualified success"}`
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"collection\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", body)
			}))
			t.Cleanup(server.Close)
			c, _, _, _ := resultCollectionProviderFixture(t, server.URL+"/v1", true)
			c.providerBoundaryStart = func(context.Context, string) error { return nil }
			c.delegatedTasks = make(map[string]int)
			testTaskCache(c).entries = make(map[string][]cachedTaskEntry)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const credentialTarget = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
			gateway := newDynamicToolGateway(c, nil, nil)
			worker := scriptWorker(scriptedTurn{stream: func(ctx context.Context, call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
				limit := 3
				if scenario == "successful_loop" {
					limit = 4
				}
				for i := range limit + 1 {
					id := fmt.Sprintf("call-%d", i)
					input := `{"action":"call","target":"browser_snapshot","arguments":{}}`
					if i == 0 {
						input = `{"action":"call","target":"browser_snapshot","arguments":{"different":true}}`
					}
					if scenario == "redacted_gateway" {
						input = fmt.Sprintf(`{"action":"call","target":%q,"arguments":{"different":%t}}`, credentialTarget, i == 0)
					}
					if err := call.OnToolCall(fantasy.ToolCallContent{ToolCallID: id, ToolName: "use_dynamic_tool", Input: input}); err != nil {
						if scenario == "cancelled" {
							cancel()
						}
						return textAgentResult("retained observation"), err
					}
					var result fantasy.ToolResultOutputContent = fantasy.ToolResultOutputContentError{Error: errors.New("source not readable")}
					if scenario == "redacted_gateway" {
						response, err := gateway.Run(ctx, fantasy.ToolCall{ID: id, Name: dynamicToolGatewayName, Input: input})
						if err != nil || !response.IsError {
							t.Fatalf("unauthorized gateway response=%#v err=%v", response, err)
						}
						result = fantasy.ToolResultOutputContentError{Error: errors.New(response.Content)}
					}
					if scenario == "successful_loop" {
						result = fantasy.ToolResultOutputContentText{Text: `{"status":"source_unavailable","citable":false,"exhausted":true}`}
					}
					if err := call.OnToolResult(fantasy.ToolResultContent{ToolCallID: id, ToolName: "use_dynamic_tool", Result: result}); err != nil {
						return nil, err
					}
				}
				return nil, errors.New("loop was not stopped")
			}})
			c.workerAgentOverride = worker
			_, runErr := c.ExecuteTasks(withTestAuxiliaryInvocationContext(ctx), []TaskDef{{Agent: "worker", Goal: "Collect research with accurate gaps", SideEffect: SideEffectBrowserInteraction, Recovery: RecoveryManual, Execution: ExecutionContract{RequiresResult: true}}})
			items := c.taskTracker.TodoList().Items()
			item := items[len(items)-1]
			cp := currentResultCollection(item)
			if worker.Calls() != 1 {
				t.Fatalf("work was replayed: %d", worker.Calls())
			}
			if scenario == "cancelled" {
				if runErr == nil || cp != nil || collections.Load() != 0 {
					t.Fatal("cancelled work started collection")
				}
				return
			}
			if cp == nil || item.ExecutionReceipt.WorkStopReason != workStopToolLoop {
				t.Fatalf("stopped work lost its collection checkpoint: err=%v detail=%s", runErr, item.Detail)
			}
			work, err := c.loadCollectionWork(t.Context(), item, cp)
			if err != nil || work.StopReason != workStopToolLoop || work.Receipt.ExitCode == nil || *work.Receipt.ExitCode != 1 {
				t.Fatalf("original work receipt was rewritten: work=%+v err=%v", work, err)
			}
			loop := item.ExecutionReceipt.ToolLoop
			wantReason, wantThreshold := "repeated_failure", 2
			if scenario == "successful_loop" {
				wantReason, wantThreshold = "repeated_success", 3
			}
			if loop == nil || loop.Reason != wantReason || loop.Threshold != wantThreshold ||
				loop.Count != wantThreshold || loop.ToolName != "use_dynamic_tool" ||
				loop.TriggerCallID != fmt.Sprintf("call-%d", wantThreshold+1) ||
				loop.ArgumentsFingerprint == "" || len(loop.Results) != wantThreshold {
				t.Fatalf("wrong loop evidence: %+v", loop)
			}
			for i, result := range loop.Results {
				if result.CallID != fmt.Sprintf("call-%d", i+1) || result.FinishedAt.IsZero() {
					t.Fatalf("wrong counted result: %+v", result)
				}
			}
			if !reflect.DeepEqual(work.Receipt.ToolLoop, loop) {
				t.Fatal("sealed work lost the loop decision")
			}
			if scenario == "redacted_gateway" {
				wantTarget := utils.RedactSecrets(credentialTarget)
				if wantTarget == credentialTarget {
					t.Fatal("fixture target did not match credential redaction")
				}
				input := fmt.Sprintf(`{"action":"call","target":%q,"arguments":{"different":false}}`, credentialTarget)
				rawHash := hashContentKey(toolCallInputFingerprint(input))
				if loop.ArgumentsFingerprint == rawHash || loop.ArgumentsFingerprint != toolLoopArgumentsFingerprint(toolCallInputFingerprint(input)) {
					t.Fatal("loop fingerprint was not derived from redacted arguments")
				}
				for _, outcome := range work.Receipt.ToolLoop.Results {
					if outcome.LogicalTool != wantTarget || outcome.ReasonCode != "dynamic_target_not_authorized" {
						t.Fatalf("sealed loop lost denied target metadata: %#v", outcome)
					}
				}
				for _, invocation := range work.Receipt.ToolInvocations {
					if invocation.LogicalTool != wantTarget {
						t.Fatal("sealed invocation exposed its original credential-like target")
					}
				}
			}
			if scenario == "invalid" {
				if runErr == nil || item.Status != TaskBlocked || cp.TurnsUsed != resultCollectionDefaultTurns {
					t.Fatalf("invalid collection did not retain bounded repair: %v %+v", runErr, cp)
				}
				c = reopenRecoveryCoordinator(t, c)
				a, err := c.AssessResultCollectionRecovery(t.Context(), item.ID)
				if err != nil || a.Disposition != RecoveryBlocked {
					t.Fatalf("restart failed to preserve the exhausted schema budget: %+v err=%v", a, err)
				}
				c.executionRunID = "result-only-recovery"
				if err := c.authorizeOperatorResultRepair(WithResultOnlyRepair(t.Context(), item.ID)); err == nil {
					t.Fatal("exhausted format correction granted after restart")
				}
				restarted := c.todoItemByID(item.ID)
				if worker.Calls() != 1 || collections.Load() != int32(resultCollectionDefaultTurns) || restarted.Status != TaskBlocked ||
					currentResultCollection(restarted).Work != cp.Work || restarted.ExecutionReceipt.TranscriptRef != work.Receipt.TranscriptRef {
					t.Fatal("exhausted repair changed the sealed work or used another turn")
				}
				return
			}
			if runErr != nil || item.Status != TaskDone || !item.ExecutionReceipt.Succeeded() || item.TypedResult.Status != TaskResultStatusCompletedWithGaps {
				t.Fatalf("valid gaps could not finish: %v status=%s", runErr, item.Status)
			}
			events, err := c.EventJournal().ReadEvents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			replayed := todoItemByID(ReduceToTodoList(events), item.ID)
			if replayed == nil || replayed.ExecutionReceipt.WorkStopReason != workStopToolLoop || replayed.TypedResult.Status != TaskResultStatusCompletedWithGaps ||
				!reflect.DeepEqual(replayed.ExecutionReceipt.ToolLoop, loop) {
				t.Fatal("replay lost the stopped work or accepted gaps")
			}
		})
	}
}

func TestResultCollectionToolLoopEligibilityPreservesHardFailures(t *testing.T) {
	for _, scenario := range []string{"read_only", "browser", "mutation", "sequence", "denial", "cancelled", "protocol", "storage"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			task := TaskDef{SideEffect: SideEffectNone}
			var err error = newToolLoopError("worker", "snapshot", 2)
			dispositions := &attemptToolDispositions{}
			switch scenario {
			case "browser":
				task.SideEffect = SideEffectBrowserInteraction
			case "mutation":
				task.SideEffect = SideEffectExternalWrite
			case "sequence":
				task.Execution.ToolSequence = []string{"snapshot"}
			case "denial":
				dispositions.add(ToolExecutionDisposition{Kind: ToolExecutionPolicyDenied})
			case "cancelled":
				cancel()
			case "protocol":
				err = newToolLoopError("worker", submitResultToolName, 2)
			case "storage":
				err = errors.New("cannot preserve transcript")
			}
			if got, want := collectableToolLoop(ctx, err, task, dispositions), scenario == "read_only" || scenario == "browser"; got != want {
				t.Fatalf("eligibility=%t want %t", got, want)
			}
		})
	}
}

func TestTerminalReportMissing(t *testing.T) {
	text := func(s string) fantasy.ResponseContent { return fantasy.ResponseContent{fantasy.TextContent{Text: s}} }
	toolCall := fantasy.ResponseContent{fantasy.ToolCallContent{ToolCallID: "read", ToolName: "view_artifact", Input: `{}`}}
	step := func(content fantasy.ResponseContent, finish fantasy.FinishReason) fantasy.StepResult {
		return fantasy.StepResult{Response: fantasy.Response{Content: content, FinishReason: finish}}
	}
	for _, tt := range []struct {
		name  string
		steps []fantasy.StepResult
		want  bool
	}{
		{name: "no steps", want: false},
		{name: "report delivered", steps: []fantasy.StepResult{step(text("Reviewed."), fantasy.FinishReasonStop)}, want: false},
		{name: "capped report", steps: []fantasy.StepResult{step(text("Partial"), fantasy.FinishReasonLength)}, want: true},
		{name: "content-filtered report", steps: []fantasy.StepResult{step(text("Partial"), fantasy.FinishReasonContentFilter)}, want: true},
		{name: "provider error finish", steps: []fantasy.StepResult{step(text("Partial"), fantasy.FinishReasonError)}, want: true},
		{name: "unrecognized finish reason", steps: []fantasy.StepResult{step(text("Partial"), fantasy.FinishReasonUnknown)}, want: true},
		{name: "filtered continuation after a delivered-looking step", steps: []fantasy.StepResult{
			step(text("I will read it."), fantasy.FinishReasonStop), step(text("Partial"), fantasy.FinishReasonContentFilter)}, want: true},
		{name: "empty terminal step after narration", steps: []fantasy.StepResult{
			step(append(text("I will read it."), toolCall...), fantasy.FinishReasonToolCalls), step(nil, fantasy.FinishReasonStop)}, want: true},
		{name: "terminal tool call", steps: []fantasy.StepResult{step(toolCall, fantasy.FinishReasonToolCalls)}, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := terminalReportMissing(tt.steps); got != tt.want {
				t.Fatalf("terminalReportMissing() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestValidateStoppedWorkClaims(t *testing.T) {
	for _, tt := range []struct {
		stopReason       string
		status           string
		runtimeCompletes bool
		wantErr          bool
	}{
		{stopReason: "work_returned", status: TaskResultStatusSuccess},
		{stopReason: workStopToolLoop, status: TaskResultStatusCompletedWithGaps},
		{stopReason: workStopToolLoop, status: TaskResultStatusCompletedWithGaps, runtimeCompletes: true, wantErr: true},
		{stopReason: workStopToolLoop, status: TaskResultStatusSuccess, wantErr: true},
		{stopReason: workStopReportIncomplete, status: TaskResultStatusPartial},
		{stopReason: workStopReportIncomplete, status: TaskResultStatusSuccess, wantErr: true},
		{stopReason: workStopReportIncomplete, status: TaskResultStatusCompletedWithGaps, wantErr: true},
	} {
		t.Run(fmt.Sprintf("%s_%s_runtime_%t", tt.stopReason, tt.status, tt.runtimeCompletes), func(t *testing.T) {
			err := validateStoppedWorkClaims(&resultCollectionWork{StopReason: tt.stopReason}, SubmitResultInput{Status: tt.status}, tt.runtimeCompletes)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateStoppedWorkClaims() = %v, wantErr %t", err, tt.wantErr)
			}
			if err != nil && localResultRejectionReason(err) != RepairFailureInvalidSchema {
				t.Fatalf("rejection reason = %s, want %s", localResultRejectionReason(err), RepairFailureInvalidSchema)
			}
		})
	}
}
