package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
)

func TestResultCollectionRaisesOutputLimitForRemainingCorrection(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 262144","capabilities":["completion","tools"]}`)
			return
		}
		var request map[string]any
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
			return
		}
		assertCollectorResponseChannel(t, request)
		n := calls.Add(1)
		const wantTokens = 65536
		if request["max_tokens"] != float64(wantTokens) || n != 1 {
			t.Errorf("collector call %d output limit=%v; want %d", n, request["max_tokens"], wantTokens)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		arguments := `{"result":{"status":"success","summary":"original report"}}`
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"return\",\"type\":\"function\",\"function\":{\"name\":\"return_result\",\"arguments\":%q}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", arguments)
	}))
	t.Cleanup(server.Close)
	c, item, ctx, receipt := resultCollectionProviderFixture(t, server.URL+"/v1", true, func(c *Coordinator) {
		c.session.Agents["worker"].Generation.MaxTokens = "32768"
	})
	original, err := c.beginResultCollection(ctx, item.ID, receipt, "original report")
	if err != nil {
		t.Fatal(err)
	}
	original, err = c.reserveResultCollection(ctx, original, "interrupted-response", []byte(`{"tools":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	original, err = c.recordCollectionResponse(ctx, original, []byte(`{"status":`))
	if err != nil {
		t.Fatal(err)
	}
	original, err = c.blockResultCollection(ctx, original, RepairFailureInvalidSchema)
	if err != nil {
		t.Fatal(err)
	}
	failure := &resultCollectionFailure{Reason: RepairFailureInvalidSchema, Checkpoint: original, Cause: errors.New("truncated response")}
	c.recordCollectionStopReceipt(item.ID, failure)
	c.PersistFailureWithClassAndStatus(item.Agent, item.Goal, item.ID, failure.Error(), NeedsHuman, FailureProtocol, TaskBlocked)
	c = reopenRecoveryCoordinator(t, c)
	repair := WithResultRepairMaxOutput(WithResultOnlyRepair(t.Context(), item.ID), 65536)
	a, err := c.AssessResultCollectionRecovery(repair, item.ID)
	if err != nil || validateRecoveryAssessment(a) != nil || a.Disposition != RecoveryRepairClaims ||
		a.MaxOutputTokens != 65536 || a.AdditionalTurns != 0 || a.RemainingTurns != 1 || calls.Load() != 0 {
		t.Fatalf("preview did not grant a bounded collector-only increase: %+v, %v", a, err)
	}
	if smaller, err := c.AssessResultCollectionRecovery(WithResultRepairMaxOutput(repair, 32768), item.ID); err != nil || smaller.Disposition != RecoveryBlocked {
		t.Fatalf("preview admitted an unchanged output limit: %+v, %v", smaller, err)
	}
	c.executionRunID = "repaired-collection"
	if err := c.authorizeOperatorResultRepair(repair); err != nil {
		t.Fatal(err)
	}
	worker := scriptWorker(textTurn("must not replay worker tools"))
	c.workerAgentOverride = worker
	if _, err := c.executeTask(repair, taskDefFromTodoItem(c.todoItemByID(item.ID)), item.ID); err != nil {
		t.Fatal(err)
	}
	done := c.todoItemByID(item.ID)
	cp := currentResultCollection(done)
	if done.Status != TaskDone || calls.Load() != 1 || worker.Calls() != 0 || cp.Work != original.Work ||
		cp.TurnsUsed != 2 || cp.TurnLimit != 2 {
		t.Fatal("recovery changed work, repeated the worker, or reset consumed turns")
	}
	reopened := reopenRecoveryCoordinator(t, c)
	if durable := currentResultCollection(reopened.todoItemByID(item.ID)); !sameCanonicalEvidence(durable, cp) {
		t.Fatal("replay changed the recovered checkpoint")
	}
}

func TestResultCollectionRecoversOutputExhaustionWithoutWorkerReplay(t *testing.T) {
	const limit = 32768
	const increased = 65536
	const partial = `{"status":"success","summary":"truncated`
	const complete = `{"status":"success","summary":"original report"}`
	for _, tc := range []struct {
		name         string
		legacy       bool
		outputTokens int
		failRepair   bool
		restart      bool
		workflow     bool
		cancel       bool
	}{
		{name: "provider finish reason", outputTokens: limit},
		{name: "provider grant survives cancellation and restart", outputTokens: limit, restart: true, cancel: true},
		{name: "historical grant survives restart", legacy: true, outputTokens: limit, restart: true, workflow: true},
		{name: "legacy matching final delta", legacy: true, outputTokens: limit},
		{name: "legacy below limit", legacy: true, outputTokens: limit - 1},
		{name: "legacy correction gets only one turn", legacy: true, outputTokens: limit, failRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					_, _ = fmt.Fprint(w, `{"model":"test","parameters":"num_ctx 262144","capabilities":["completion","tools"]}`)
					return
				}
				var request map[string]any
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Error(err)
					return
				}
				call := calls.Add(1)
				body, finish, wantLimit := complete, "stop", increased
				if !tc.legacy && call == 1 {
					body, finish, wantLimit = partial, "length", limit
				} else if tc.failRepair {
					body, finish = partial, "length"
				}
				if request["max_tokens"] != float64(wantLimit) {
					t.Errorf("collector request limit = %v, want %d", request["max_tokens"], wantLimit)
				}
				if wantLimit == increased && !strings.Contains(fmt.Sprint(request["messages"]), collectionOutputLimitDiagnostic) {
					t.Error("replacement collector request lost the output-limit diagnostic")
				}
				if tools, _ := request["tools"].([]any); len(tools) != 0 {
					t.Error("collector exposed tools")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, `data: {"id":"collector","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`+"\n\n", body)
				_, _ = fmt.Fprintf(w, `data: {"id":"collector","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`+"\n\ndata: [DONE]\n\n", finish)
			}))
			t.Cleanup(server.Close)

			c, item, ctx, receipt := resultCollectionTaskFixture(t, server.URL+"/v1", true, func(spec *TodoSpec) {
				if tc.workflow {
					spec.Phase, spec.ContractID = PhaseVerify, "review"
				}
			}, func(c *Coordinator) {
				c.session.Config.CollectorResponseChannel = agent.CollectorResponseTextJSON
				c.session.Agents["worker"].Generation.MaxTokens = "32768"
				if tc.workflow {
					c.session.Config.Workflow = agent.WorkflowConfig{Phases: []string{"prepare", "verify"}}
					c.session.Config.Policies.AllowPhaseSkip = true
					c.session.ContractTasks = []TaskDef{{ID: "prepare", Agent: "worker", Phase: PhasePrepare}, {ID: "review", Agent: "worker", Phase: PhaseVerify}}
					workflow, err := newRuntimeWorkflow(c.session)
					if err != nil {
						t.Fatal(err)
					}
					c.phaseWorkflow = workflow
					c.SetSessionData(NewSession())
				}
			})
			if tc.workflow {
				if err := c.phaseWorkflow.restore(PhaseVerify, map[Phase]PhaseResult{PhasePrepare: {Status: PhaseStatusSuccess}}, "", NewRetryState()); err != nil {
					t.Fatal(err)
				}
			}
			id := item.ID
			def := c.session.Agents[item.Agent]
			var failure *resultCollectionFailure
			initialCalls, additional := int32(1), 0
			if tc.legacy {
				initialCalls, additional = 0, 1
				cp, err := c.beginResultCollection(ctx, id, receipt, "original report")
				if err != nil {
					t.Fatal(err)
				}
				for _, turn := range []struct {
					body string
					used int
				}{{"", limit}, {partial, tc.outputTokens}} {
					invocation := fmt.Sprintf("collector-%d", cp.TurnsUsed+1)
					_, request, err := c.prepareCollectionInvocation(ctx, def, cp, invocation, "")
					if err != nil {
						t.Fatal(err)
					}
					cp, err = c.reserveResultCollection(ctx, cp, invocation, request)
					if err != nil {
						t.Fatal(err)
					}
					cp, err = c.recordCollectionResponseUsage(ctx, cp, []byte(turn.body), ExecutionUsage{OutputTokens: turn.used}, nil)
					if err != nil {
						t.Fatal(err)
					}
					cp, err = c.recordCollectionSchemaFailure(ctx, cp)
					if err != nil {
						t.Fatal(err)
					}
				}
				failure, _ = errors.AsType[*resultCollectionFailure](c.collectionFailure(ctx, cp, RepairFailureInvalidSchema, errors.New("unexpected end of JSON")))
			} else {
				err := c.collectReturnedWork(ctx, def, receipt, "original report", "review")
				failure, _ = errors.AsType[*resultCollectionFailure](err)
				if failure == nil || failure.Reason != repairFailureCollectionOutputLimit {
					t.Fatalf("collector failure = %v", err)
				}
			}
			original := failure.Checkpoint
			c.recordCollectionStopReceipt(id, failure)
			c.PersistFailureWithClassAndStatus(item.Agent, item.Goal, id, failure.Error(), NeedsHuman, FailureProtocol, TaskBlocked)
			reopen := reopenRecoveryCoordinator
			if tc.workflow {
				if err := c.phaseWorkflow.observe(c.taskTracker.TodoList().Items()); err == nil {
					t.Fatal("workflow did not fail on the blocked result")
				}
				c.saveCheckpoint()
				reopen = reopenCollectedWorkflowCoordinator
			}
			c = reopen(t, c)
			repair := WithResultOnlyRepair(t.Context(), id)
			if a, err := c.AssessResultCollectionRecovery(repair, id); err != nil || a.Disposition != RecoveryBlocked {
				t.Fatalf("preview without a higher output limit = %+v, %v", a, err)
			}
			repair = WithResultRepairMaxOutput(repair, increased)
			a, err := c.AssessResultCollectionRecovery(repair, id)
			if tc.legacy && tc.outputTokens != limit {
				if err != nil || a.Disposition != RecoveryBlocked || calls.Load() != initialCalls {
					t.Fatalf("preview granted a legacy response below its limit: %+v, %v", a, err)
				}
				return
			}
			if err != nil || validateRecoveryAssessment(a) != nil || a.OutputLimit == nil ||
				a.OutputLimit.OriginalMaxOutputTokens != limit || a.Disposition != RecoveryResumeCollection ||
				a.AdditionalTurns != additional || calls.Load() != initialCalls {
				t.Fatalf("preview did not grant one higher-limit collector turn: %+v, %v", a, err)
			}
			c.executionRunID = "higher-limit-collection"
			if err := c.authorizeOperatorResultRepair(repair); err != nil {
				t.Fatal(err)
			}
			if tc.cancel {
				cancelled, cancel := context.WithCancel(repair)
				cancel()
				pending := c.todoItemByID(id)
				if _, err := c.resumeCollectedTask(cancelled, taskDefFromTodoItem(pending), pending); !errors.Is(err, context.Canceled) {
					t.Fatalf("pre-reservation interruption = %v", err)
				}
				c.finalizeRemainingTasks(context.Canceled)
				if !HasPendingCollectionOutputRepair(c.todoItemByID(id)) || calls.Load() != initialCalls {
					t.Fatal("pre-reservation cancellation spent or discarded the authorized turn")
				}
			}
			resume := repair
			if tc.restart {
				c = reopen(t, c)
				c.executionRunID = "restart-after-grant"
				if tc.workflow {
					if err := c.admitFailedWorkflowResultRepair(repair); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.authorizeOperatorResultRepair(WithResultRepairMaxOutput(repair, increased+1)); err == nil {
					t.Fatal("pending grant accepted a different output limit")
				}
				if err := c.authorizeOperatorResultRepair(repair); err != nil {
					t.Fatal(err)
				}
				if !tc.workflow {
					resume = t.Context()
				}
			}
			worker := scriptWorker(textTurn("must not repeat saved work"))
			c.workerAgentOverride = worker
			_, err = c.executeTask(resume, taskDefFromTodoItem(c.todoItemByID(id)), id)
			done := c.todoItemByID(id)
			cp := currentResultCollection(done)
			if cp == nil || len(collectionRepairGrants(done.ExecutionReceipt)) != 1 ||
				calls.Load() != initialCalls+1 || worker.Calls() != 0 || cp.Work != original.Work ||
				cp.TurnsUsed != original.TurnsUsed+1 || cp.TurnLimit != original.TurnLimit+additional {
				t.Fatalf("recovery state=%s calls=%d worker=%d grants=%d checkpoint=%+v err=%v", done.Status, calls.Load(), worker.Calls(), len(collectionRepairGrants(done.ExecutionReceipt)), cp, err)
			}
			reopened := reopen(t, c)
			item = reopened.todoItemByID(id)
			after := currentResultCollection(item)
			if !sameCanonicalEvidence(after, cp) {
				t.Fatal("replay changed the recovered checkpoint")
			}
			if tc.failRepair {
				a, err := reopened.AssessResultCollectionRecovery(WithResultRepairMaxOutput(repair, increased+1), id)
				if err != nil || a.Disposition != RecoveryBlocked || calls.Load() != initialCalls+1 {
					t.Fatalf("failed repair acquired another turn: %+v, %v", a, err)
				}
				return
			}
			if tc.workflow {
				if err := reopened.reconcileCollectedWorkflow(t.Context()); err != nil || reopened.phaseWorkflow.State() == PhaseFailed {
					t.Fatalf("completed correction did not reopen workflow: %v", err)
				}
			}
			if err != nil || item.Status != TaskDone {
				t.Fatalf("recovered status = %s, %v", item.Status, err)
			}
			result, err := reopened.acceptedCollectionResult(t.Context(), item, after)
			if err != nil || result.Summary != "original report" {
				t.Fatalf("recovered claims were not accepted: %v", err)
			}
		})
	}
}
