package team

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/agent"
)

func TestResultCollectionRaisesOutputLimitForRemainingCorrection(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	const limit = 32768
	const increased = 65536
	const partial = `{"status":"success","summary":"truncated`
	const complete = `{"status":"success","summary":"original report"}`
	for _, tc := range []struct {
		name           string
		legacy         bool
		outputTokens   int
		failRepair     bool
		resumeTurn     bool
		restartAfter   string
		cancelInFlight bool
		workflow       bool
		unclosedFence  bool
	}{
		{name: "provider finish reason", outputTokens: limit},
		{name: "complete object without closing fence", outputTokens: limit, unclosedFence: true},
		{name: "sealed response after ordinary restart", outputTokens: limit, resumeTurn: true},
		{name: "restart after grant", outputTokens: limit, restartAfter: "grant"},
		{name: "restart after sealed correction", outputTokens: limit, restartAfter: "returned"},
		{name: "restart after lost correction", outputTokens: limit, restartAfter: "lost"},
		{name: "restart after collector cancellation", outputTokens: limit, restartAfter: "lost", cancelInFlight: true},
		{name: "failed workflow", outputTokens: limit, workflow: true},
		{name: "failed workflow restart after grant", outputTokens: limit, restartAfter: "grant", workflow: true},
		{name: "legacy matching final delta", legacy: true, outputTokens: limit},
		{name: "legacy below limit", legacy: true, outputTokens: limit - 1},
		{name: "legacy correction gets only one turn", legacy: true, outputTokens: limit, failRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			cancelCorrection := make(chan context.CancelFunc, 1)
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
				if !tc.legacy && !tc.resumeTurn && call <= 2 {
					body, finish, wantLimit = partial, "length", limit
					if tc.unclosedFence {
						body = "```json\n" + complete
					}
				} else if tc.failRepair {
					body, finish = partial, "length"
				}
				if request["max_tokens"] != float64(wantLimit) {
					t.Errorf("collector request limit = %v, want %d", request["max_tokens"], wantLimit)
				}
				if wantLimit == increased && !strings.Contains(fmt.Sprint(request["messages"]), collectionOutputLimitDiagnostic) {
					t.Error("higher-limit collector request lost the output-limit diagnostic")
				}
				if tools, _ := request["tools"].([]any); len(tools) != 0 {
					t.Error("collector exposed tools")
				}
				if tc.cancelInFlight && call == 3 {
					// Cancel only after the collector's request reaches the server.
					cancel := <-cancelCorrection
					cancel()
					<-r.Context().Done()
					return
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
			initialCalls, additional := int32(2), 1
			if tc.legacy || tc.resumeTurn {
				initialCalls = 0
				cp, err := c.beginResultCollection(ctx, id, receipt, "original report")
				if err != nil {
					t.Fatal(err)
				}
				for index, turn := range []struct {
					body string
					used int
				}{{"", limit}, {partial, tc.outputTokens}} {
					if tc.resumeTurn && index == 1 {
						c.executionRunID = "ordinary-reservation-resume"
					}
					invocation := fmt.Sprintf("collector-%d", cp.TurnsUsed+1)
					_, request, err := c.prepareCollectionInvocation(ctx, def, cp, invocation, "")
					if err != nil {
						t.Fatal(err)
					}
					cp, err = c.reserveResultCollection(ctx, cp, invocation, request)
					if err != nil {
						t.Fatal(err)
					}
					if tc.resumeTurn && index == 1 {
						sealCappedCollectorResponse(t, c, ctx, cp, turn.body, turn.used)
						c.executionRunID = "ordinary-publication-resume"
						err := c.collectWorkResult(WithSessionResume(ctx), def, cp)
						failure, _ = errors.AsType[*resultCollectionFailure](err)
						if failure == nil || failure.Reason != repairFailureCollectionOutputLimit {
							t.Fatalf("restored collector failure = %v", err)
						}
						break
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
				if failure == nil {
					failure, _ = errors.AsType[*resultCollectionFailure](c.collectionFailure(ctx, cp, RepairFailureInvalidSchema, errors.New("unexpected end of JSON")))
				}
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
			repair = WithSessionResume(repair)
			expectedCalls := initialCalls + 1
			worker := scriptWorker(textTurn("must not repeat saved work"))
			if tc.cancelInFlight {
				c.workerAgentOverride = worker
				cancelled, cancel := context.WithTimeout(repair, 10*time.Second)
				cancelCorrection <- cancel
				_, err := c.executeTask(cancelled, taskDefFromTodoItem(c.todoItemByID(id)), id)
				cancel()
				current := c.todoItemByID(id)
				cp := currentResultCollection(current)
				if !errors.Is(err, context.Canceled) || CollectionOutputRepairLimit(current) != increased ||
					calls.Load() != expectedCalls || worker.Calls() != 0 || cp == nil ||
					cp.State != ResultCollectionInFlight || cp.TurnsUsed != 3 || cp.Response != nil || cp.Work != original.Work {
					t.Fatalf("cancelled correction has checkpoint %+v, collector calls %d, worker calls %d: %v", cp, calls.Load(), worker.Calls(), err)
				}
			} else if tc.restartAfter == "returned" || tc.restartAfter == "lost" {
				cp := currentResultCollection(c.todoItemByID(id))
				resume, err := c.restoreCollectionContext(repair, cp)
				if err != nil {
					t.Fatal(err)
				}
				const invocation = "interrupted-correction"
				_, request, err := c.prepareCollectionInvocation(resume, def, cp, invocation, "")
				if err != nil {
					t.Fatal(err)
				}
				cp, err = c.reserveResultCollection(resume, cp, invocation, request)
				if err != nil {
					t.Fatal(err)
				}
				if tc.restartAfter == "returned" {
					sealCappedCollectorResponse(t, c, resume, cp, complete, increased)
				}
				expectedCalls = initialCalls
			}
			if tc.restartAfter != "" {
				c = reopen(t, c)
				c.workerAgentOverride = worker
				c.executionRunID = "resume-authorized-correction"
				if err := c.admitFailedWorkflowResultRepair(WithSessionResume(t.Context())); err == nil {
					t.Fatal("failed workflow accepted an unselected correction")
				}
				if err := c.authorizeOperatorResultRepair(WithResultRepairMaxOutput(repair, increased+1)); err == nil {
					t.Fatal("restart changed the existing grant's ceiling")
				}
				if err := c.admitFailedWorkflowResultRepair(repair); err != nil {
					t.Fatal(err)
				}
				if err := c.authorizeOperatorResultRepair(repair); err != nil {
					t.Fatal(err)
				}
				if tc.restartAfter == "lost" {
					finalizeOrdinaryResume(t, c, id)
					if CollectionOutputRepairLimit(c.todoItemByID(id)) != increased || calls.Load() != expectedCalls {
						t.Fatal("ordinary resume settled or replayed the reserved correction")
					}
					c.finalizeRemainingTasks(context.Canceled)
					if CollectionOutputRepairLimit(c.todoItemByID(id)) != increased {
						t.Fatal("run cancellation discarded the reserved correction before it was settled")
					}
					_, err := c.executeTask(repair, taskDefFromTodoItem(c.todoItemByID(id)), id)
					lost := c.todoItemByID(id)
					cp := currentResultCollection(lost)
					if err == nil || cp == nil || lost.Status != TaskBlocked || cp.State != ResultCollectionBlocked || cp.TurnsUsed != 3 ||
						calls.Load() != expectedCalls || CollectionOutputRepairLimit(lost) != 0 || cp.Work != original.Work || worker.Calls() != 0 {
						t.Fatalf("lost correction has checkpoint %+v, collector calls %d, worker calls %d: %v", cp, calls.Load(), worker.Calls(), err)
					}
					a, err := c.AssessResultCollectionRecovery(WithResultRepairMaxOutput(WithResultOnlyRepair(t.Context(), id), increased+1), id)
					if err != nil || a.Disposition != RecoveryBlocked || calls.Load() != expectedCalls {
						t.Fatalf("lost correction acquired another turn: %+v, %v", a, err)
					}
					return
				}
				if _, err := c.executeTask(WithSessionResume(t.Context()), taskDefFromTodoItem(c.todoItemByID(id)), id); err == nil ||
					CollectionOutputRepairLimit(c.todoItemByID(id)) != increased || calls.Load() != initialCalls {
					t.Fatalf("plain resume consumed the authorized correction: %v", err)
				}
				cancelled, cancel := context.WithCancel(repair)
				cancel()
				if _, err := c.executeTask(cancelled, taskDefFromTodoItem(c.todoItemByID(id)), id); err == nil ||
					CollectionOutputRepairLimit(c.todoItemByID(id)) != increased || calls.Load() != initialCalls {
					t.Fatalf("cancellation stranded the authorized correction: %v", err)
				}
				finalizeOrdinaryResume(t, c, id)
				if CollectionOutputRepairLimit(c.todoItemByID(id)) != increased || calls.Load() != initialCalls {
					t.Fatal("ordinary resume completion stranded the authorized correction")
				}
				for _, cause := range []error{context.Canceled, context.DeadlineExceeded, ErrInvocationStalled, errors.New("coordinator failed")} {
					c.finalizeRemainingTasks(cause)
					if CollectionOutputRepairLimit(c.todoItemByID(id)) != increased || calls.Load() != initialCalls {
						t.Fatalf("run termination (%v) stranded the authorized correction", cause)
					}
				}
				if err := c.terminalizeEmergencyInterruptedTasks(); err != nil || CollectionOutputRepairLimit(c.todoItemByID(id)) != increased {
					t.Fatalf("forced interruption stranded the authorized correction: %v", err)
				}
			}
			c.workerAgentOverride = worker
			_, err = c.executeTask(repair, taskDefFromTodoItem(c.todoItemByID(id)), id)
			done := c.todoItemByID(id)
			cp := currentResultCollection(done)
			if calls.Load() != expectedCalls || worker.Calls() != 0 || cp.Work != original.Work ||
				cp.TurnsUsed != original.TurnsUsed+1 || cp.TurnLimit != original.TurnLimit+additional {
				t.Fatalf("repair status=%s, collector calls=%d (want %d), worker calls=%d, turns=%d/%d (want %d/%d), same work=%t, err=%v",
					done.Status, calls.Load(), expectedCalls, worker.Calls(), cp.TurnsUsed, cp.TurnLimit, original.TurnsUsed+1, original.TurnLimit+additional, cp.Work == original.Work, err)
			}
			reopened := reopen(t, c)
			item = reopened.todoItemByID(id)
			after := currentResultCollection(item)
			if !sameCanonicalEvidence(after, cp) {
				t.Fatal("replay changed the recovered checkpoint")
			}
			if tc.failRepair {
				a, err := reopened.AssessResultCollectionRecovery(WithResultRepairMaxOutput(repair, increased+1), id)
				if err != nil || a.Disposition != RecoveryBlocked || calls.Load() != expectedCalls {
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

// An ordinary resume cannot continue an authorized correction. Its normal
// completion must leave the grant for the explicit repair.
func finalizeOrdinaryResume(t *testing.T, c *Coordinator, id string) {
	t.Helper()
	if _, err := c.ResumeInterruptedTasks(WithSessionResume(t.Context())); err == nil {
		t.Fatal("ordinary resume continued the authorized correction")
	}
	c.finalizeNormalCompletion()
	if item := c.todoItemByID(id); item.Status == TaskError || item.Status == TaskBlocked {
		t.Fatalf("ordinary resume finalized the authorized correction as %s", item.Status)
	}
	unresolved := UnresolvedTaskReferences(c.taskTracker.TodoList().Items())
	outcome := EvaluateRunOutcome(RunEvaluationInput{UnresolvedTasks: unresolved})
	if !slices.ContainsFunc(unresolved, func(ref TaskReference) bool { return ref.ID == id }) || IsRunOutcomeSuccess(outcome.Outcome) {
		t.Fatalf("retained correction left the run %s with unresolved %+v", outcome.Outcome, unresolved)
	}
}

// Simulate the provider return committing before its Received journal event.
func sealCappedCollectorResponse(t *testing.T, c *Coordinator, ctx context.Context, cp *ResultCollectionCheckpoint, text string, tokens int) {
	t.Helper()
	name, digest, err := c.collectionResponseDocument(cp)
	if err != nil {
		t.Fatal(err)
	}
	response := resultCollectionBlob{Kind: "response", Data: []byte(text), OutputLimited: new(true)}
	body, _, err := encodeCollectionBlob(cp, response)
	if err != nil {
		t.Fatal(err)
	}
	returned := returnedCollectionResponse{InvocationSHA256: digest, BodySHA256: sha256HexBytes(body), Body: body, Usage: ExecutionUsage{OutputTokens: tokens}}
	encoded, err := json.Marshal(returned, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.sealCollectionDocument(ctx, name, encoded); err != nil {
		t.Fatal(err)
	}
}
